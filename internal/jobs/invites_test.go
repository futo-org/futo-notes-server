package jobs_test

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"testing"
	"time"
	"uuid"

	"futo-notes-server/internal/auth"
	"futo-notes-server/internal/collections"
	"futo-notes-server/internal/db"
	"futo-notes-server/internal/dbtest"
	"futo-notes-server/internal/invites"
	"futo-notes-server/internal/jobs"
)

func TestReapInvitesKeepsEachForADay(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) { testReapInvites(t, dbtest.SQLite(t)) })
	t.Run("postgres", func(t *testing.T) { testReapInvites(t, dbtest.Postgres(t, "JOBS_TEST_DATABASE_URL")) })
}

func testReapInvites(t *testing.T, database *db.DB) {
	ctx := t.Context()
	user, err := auth.UpsertUserByEmail(ctx, database, "invites-"+uuid.NewV7().String()+"@example.invalid", "Invites")
	if err != nil {
		t.Fatal(err)
	}
	dbtest.CleanupExec(t, database, `DELETE FROM users WHERE id = $1`, user.ID)
	collection, _, err := collections.Claim(ctx, database, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (collections.Keys{DB: database}).Put(ctx, user.ID, collection.ID, collections.KeyInput{
		KeySalt: "salt", KeyKDF: []byte(`{"name":"argon2id"}`), EncryptedVaultKey: "vault",
	}, nil); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	ago := func(d time.Duration) any { return db.Timestamp(now.Add(-d)) }
	later := db.Timestamp(now.Add(time.Hour))
	for _, tt := range []struct {
		name                         string
		expiresAt, usedAt, cancelled any
		reaped                       bool
	}{
		{"pending", later, nil, nil, false},
		{"expired an hour ago", ago(time.Hour), nil, nil, false},
		{"expired over a day ago", ago(25 * time.Hour), nil, nil, true},
		{"used an hour ago", later, ago(time.Hour), nil, false},
		{"used over a day ago", later, ago(25 * time.Hour), nil, true},
		{"cancelled an hour ago", later, nil, ago(time.Hour), false},
		{"cancelled over a day ago", later, nil, ago(25 * time.Hour), true},
	} {
		var b [32]byte
		if _, err := rand.Read(b[:]); err != nil {
			t.Fatal(err)
		}
		invite, err := invites.Create(ctx, database, user.ID, collection.ID, base64.RawURLEncoding.EncodeToString(b[:]), auth.AccessRead, "sealed")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := database.ExecContext(ctx, `UPDATE invites SET expires_at = $2, used_at = $3, cancelled_at = $4 WHERE id = $1`,
			invite.ID, tt.expiresAt, tt.usedAt, tt.cancelled); err != nil {
			t.Fatal(err)
		}
		if _, err := jobs.ReapInvites(ctx, database); err != nil {
			t.Fatal(err)
		}
		_, err = invites.Get(ctx, database, user.ID, invite.ID)
		if gone := errors.Is(err, invites.ErrNotFound); gone != tt.reaped || err != nil && !gone {
			t.Errorf("%s: after reaping, Get err = %v, want reaped %t", tt.name, err, tt.reaped)
		}
	}
}
