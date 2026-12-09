package db_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"futo-notes-server/internal/auth"
	"futo-notes-server/internal/blobs"
	"futo-notes-server/internal/collections"
	"futo-notes-server/internal/db"
	"futo-notes-server/internal/dbtest"
	"futo-notes-server/internal/events"
	"futo-notes-server/internal/invites"
	"futo-notes-server/internal/jobs"
	"futo-notes-server/internal/objects"
	"uuid"
)

func TestMigratePostgresToSQLitePreservesApplicationState(t *testing.T) {
	sourceURL := dbtest.PostgresURL(t, "MIGRATION_TEST_DATABASE_URL")
	source := dbtest.Postgres(t, "MIGRATION_TEST_DATABASE_URL")
	ctx := context.Background()

	runID := uuid.NewV7().String()
	user, err := auth.UpsertUserByEmail(ctx, source, "migration-"+runID+"@example.invalid", "Migration Fixture")
	if err != nil {
		t.Fatal(err)
	}
	configKey := "migration-test-" + runID
	dbtest.CleanupExec(t, source, `DELETE FROM users WHERE id = $1`, user.ID)
	dbtest.CleanupExec(t, source, `DELETE FROM server_config WHERE key = $1`, configKey)

	collection, created, err := collections.Claim(ctx, source, user.ID)
	if err != nil || !created {
		t.Fatalf("Claim() = %#v, %t, %v", collection, created, err)
	}
	wantKDF := json.RawMessage(`{"z":1,"a":2,"z":3}`)
	if _, err := (collections.Keys{DB: source}).Put(ctx, user.ID, collection.ID, collections.KeyInput{
		KeySalt: "migration-salt", KeyKDF: wantKDF, EncryptedVaultKey: "migration-wrapped-key",
	}, nil); err != nil {
		t.Fatalf("Keys.Put() = %v", err)
	}
	token, err := auth.CreateSession(ctx, source, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	inviteToken := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("t", 16) + runID[:16]))
	invite, err := invites.Create(ctx, source, user.ID, collection.ID, inviteToken, auth.AccessRead, "sealed-vault-key")
	if err != nil {
		t.Fatal(err)
	}
	redeemed, err := invites.Redeem(ctx, source, inviteToken, invites.Device{Name: "Migration agent", IP: "192.0.2.7", UserAgent: "migration-test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	store := &blobs.Store{Dir: filepath.Join(t.TempDir(), "blobs")}
	blobKey, err := blobs.Stage(ctx, source, store, user.ID, []byte("migration encrypted payload"))
	if err != nil {
		t.Fatal(err)
	}
	createdObject, err := objects.New(source, events.PostgresPublisher{}).Create(ctx,
		objects.Mutation{UserID: user.ID, CollectionID: collection.ID, MutationID: "migration-create"}, objects.StagedBlob(blobKey))
	if err != nil {
		t.Fatalf("Create() = %#v, %v", createdObject, err)
	}
	if _, err := source.ExecContext(ctx, `INSERT INTO server_config (key, value) VALUES ($1, $2)`, configKey, "migration-value"); err != nil {
		t.Fatal(err)
	}

	targetPath := filepath.Join(t.TempDir(), "notes.db")
	var summary bytes.Buffer
	if err := db.MigratePostgresToSQLite(ctx, sourceURL, "sqlite:"+targetPath, &summary); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary.String(), "row counts, collection versions, blob bytes, integrity, foreign keys: ok") {
		t.Fatalf("migration summary did not report verification:\n%s", summary.String())
	}

	target, err := db.Open("sqlite:"+targetPath, db.Options{BlobDir: store.Dir})
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	if session, err := auth.ValidateSession(ctx, target, token); err != nil || session.User.ID != user.ID {
		t.Fatalf("ValidateSession() = %#v, %v", session, err)
	}
	if session, err := auth.ValidateSession(ctx, target, redeemed.Token); err != nil || session.Kind != auth.KindAgent || session.Access != auth.AccessRead {
		t.Fatalf("agent ValidateSession() = %#v, %v", session, err)
	}
	copiedInvite, err := invites.Get(ctx, target, user.ID, invite.ID)
	if err != nil || copiedInvite.Status(time.Now()) != invites.StatusUsed || copiedInvite.SessionID == nil {
		t.Fatalf("copied invite = %#v, %v", copiedInvite, err)
	}
	agent, err := auth.GetSession(ctx, target, user.ID, *copiedInvite.SessionID)
	if err != nil || agent.DeviceName == nil || *agent.DeviceName != "Migration agent" || agent.IP == nil || *agent.IP != "192.0.2.7" || agent.UserAgent != "migration-test" {
		t.Fatalf("copied agent session = %#v, %v", agent, err)
	}
	key, claimed, err := (collections.Keys{DB: target}).Get(ctx, user.ID, collection.ID)
	if err != nil || !claimed {
		t.Fatalf("Keys.Get() = %#v, %t, %v", key, claimed, err)
	}
	var wantKDFValue, gotKDFValue any
	if err := json.Unmarshal(wantKDF, &wantKDFValue); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(key.KeyKDF, &gotKDFValue); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotKDFValue, wantKDFValue) {
		t.Fatalf("key KDF = %s, want semantic JSON %s", key.KeyKDF, wantKDF)
	}
	gotObject, err := objects.New(target, nil).Get(ctx, user.ID, collection.ID, createdObject.Object.ID)
	if err != nil || gotObject.BlobKey == nil || *gotObject.BlobKey != blobKey {
		t.Fatalf("Get() = %#v, %v", gotObject, err)
	}
	recovered, err := objects.New(target, nil).RecoverCreate(ctx, user.ID, collection.ID, "migration-create")
	if err != nil || recovered.Object.ID != createdObject.Object.ID {
		t.Fatalf("RecoverCreate() = %#v, %v", recovered, err)
	}
	var configValue string
	if err := target.QueryRowContext(ctx, `SELECT value FROM server_config WHERE key = $1`, configKey).Scan(&configValue); err != nil || configValue != "migration-value" {
		t.Fatalf("server_config value = %q, %v", configValue, err)
	}
	file, err := store.Open(blobKey)
	if err != nil {
		t.Fatalf("opening unchanged blob: %v", err)
	}
	_ = file.Close()
	if _, err := jobs.ExpireMutationResults(ctx, target); err != nil {
		t.Fatalf("running retention after migration: %v", err)
	}
	if sourceObject, err := objects.New(source, nil).Get(ctx, user.ID, collection.ID, createdObject.Object.ID); err != nil {
		t.Fatalf("source was modified: object=%#v err=%v", sourceObject, err)
	}
}
