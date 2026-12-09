package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"futo-notes-server/internal/db"
	"futo-notes-server/internal/dbtest"
)

func TestGenerateToken(t *testing.T) {
	tok := GenerateToken()
	if len(tok) != 64 {
		t.Fatalf("token length = %d, want 64 hex chars", len(tok))
	}
	if _, err := hex.DecodeString(tok); err != nil {
		t.Fatalf("token is not hex: %v", err)
	}
	if GenerateToken() == tok {
		t.Fatal("two tokens are identical")
	}
}

func TestHashToken(t *testing.T) {
	// The stored hash must be SHA-256 of the hex string itself, not of the
	// decoded bytes — sessions created by the TS server depend on this.
	raw := "00ff"
	want := sha256.Sum256([]byte{'0', '0', 'f', 'f'})
	if !slices.Equal(HashToken(raw), want[:]) {
		t.Fatal("hash is not SHA-256 of the hex string")
	}
	// A server from before agent sessions looks a token up by the SHA-256 of
	// whatever string the client sent, which is always sha256.Size bytes. An
	// agent credential's stored hash has another length, so no string handed
	// to such a server finds it, the agent's own token with any prefix
	// included.
	if got := HashToken(GenerateAgentToken()); len(got) == sha256.Size {
		t.Fatalf("an agent credential's hash is %d bytes, which an old server's SHA-256 lookup can produce", len(got))
	}
	// A legacy storage refresh successor is 43 base64url characters and can
	// start with anything, "fna_" included: it is not an agent credential,
	// and keeps the plain SHA-256 every server looks it up by.
	legacy := "fna_" + strings.Repeat("A", 39)
	if plain := sha256.Sum256([]byte(legacy)); IsAgentCredential(legacy) || !slices.Equal(HashToken(legacy), plain[:]) {
		t.Fatalf("legacy token %q is taken for an agent credential", legacy)
	}
	if !IsAgentCredential(GenerateAgentToken()) {
		t.Fatal("an agent token is not recognized")
	}
}

func TestValidateSession(t *testing.T) {
	database := dbtest.SQLite(t)
	user, err := UpsertUserByEmail(t.Context(), database, "session@example.invalid", "Session")
	if err != nil {
		t.Fatal(err)
	}
	token, err := CreateSession(t.Context(), database, user.ID)
	if err != nil {
		t.Fatal(err)
	}

	session, err := ValidateSession(t.Context(), database, token)
	if err != nil {
		t.Fatal(err)
	}
	if session.User != user {
		t.Fatalf("session user = %#v, want %#v", session.User, user)
	}

	if _, err := ValidateSession(t.Context(), database, "unknown"); !errors.Is(err, ErrNoSession) {
		t.Fatalf("unknown token: err = %v, want ErrNoSession", err)
	}

	if _, err := database.ExecContext(t.Context(), `UPDATE sessions SET expires_at = $1`,
		db.Timestamp(time.Now().Add(-time.Minute))); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateSession(t.Context(), database, token); !errors.Is(err, ErrNoSession) {
		t.Fatalf("expired token: err = %v, want ErrNoSession", err)
	}
	var remaining int
	if err := database.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("expired session rows = %d, want 0 after presentation", remaining)
	}
}

func TestAccessPermits(t *testing.T) {
	for _, tt := range []struct {
		have, need Access
		want       bool
	}{
		{AccessFull, AccessFull, true},
		{AccessFull, AccessWrite, true},
		{AccessFull, AccessRead, true},
		{AccessWrite, AccessFull, false},
		{AccessWrite, AccessWrite, true},
		{AccessWrite, AccessRead, true},
		{AccessRead, AccessFull, false},
		{AccessRead, AccessWrite, false},
		{AccessRead, AccessRead, true},
		{"", AccessRead, false},
		{"admin", AccessRead, false},
		{AccessFull, "", false},
	} {
		if got := tt.have.Permits(tt.need); got != tt.want {
			t.Errorf("%q.Permits(%q) = %t, want %t", tt.have, tt.need, got, tt.want)
		}
	}
}

// sessionTimes reads a session's last use and expiry.
func sessionTimes(t *testing.T, database *db.DB, id string) (lastUsedAt, expiresAt time.Time) {
	t.Helper()
	var lastUsed, expires db.Time
	if err := database.QueryRowContext(t.Context(), `SELECT last_used_at, expires_at FROM sessions WHERE id = $1`, id).
		Scan(&lastUsed, &expires); err != nil {
		t.Fatal(err)
	}
	return lastUsed.Time, expires.Time
}

func insertTestSession(t *testing.T, database *db.DB, userID string, s NewSession) (token, id string) {
	t.Helper()
	tx, err := database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Discard()
	token, id, err = InsertSession(t.Context(), tx, userID, s)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return token, id
}

func TestValidateSessionRecordsUseAtMostHourly(t *testing.T) {
	database := dbtest.SQLite(t)
	user, err := UpsertUserByEmail(t.Context(), database, "slide@example.invalid", "Slide")
	if err != nil {
		t.Fatal(err)
	}
	set := func(id string, lastUsedAt, expiresAt time.Time) {
		t.Helper()
		if _, err := database.ExecContext(t.Context(), `UPDATE sessions SET last_used_at = $2, expires_at = $3 WHERE id = $1`,
			id, db.Timestamp(lastUsedAt), db.Timestamp(expiresAt)); err != nil {
			t.Fatal(err)
		}
	}
	near := func(got, want time.Time) bool { return got.Sub(want).Abs() < time.Minute }

	for _, tt := range []struct {
		kind  Kind
		slide bool
	}{{KindAgent, true}, {KindDevice, false}} {
		token, id := insertTestSession(t, database, user.ID, NewSession{Kind: tt.kind, Access: AccessRead})
		if lastUsed, expires := sessionTimes(t, database, id); !near(lastUsed, time.Now()) ||
			tt.kind == KindAgent && !near(expires, time.Now().Add(AgentSessionTTL)) ||
			tt.kind == KindDevice && !near(expires, time.Now().Add(SessionTTL)) {
			t.Fatalf("%s: new session last used %v, expires %v", tt.kind, lastUsed, expires)
		}

		// Used within the hour: nothing is written.
		recent := time.Now().Add(-30 * time.Minute).Truncate(time.Millisecond)
		marker := time.Now().Add(48 * time.Hour).Truncate(time.Millisecond)
		set(id, recent, marker)
		session, err := ValidateSession(t.Context(), database, token)
		if err != nil || session.Kind != tt.kind || session.Access != AccessRead {
			t.Fatalf("%s: ValidateSession() = %#v, %v", tt.kind, session, err)
		}
		if lastUsed, expires := sessionTimes(t, database, id); !lastUsed.Equal(recent) || !expires.Equal(marker) {
			t.Fatalf("%s: a use within the hour wrote last used %v, expires %v", tt.kind, lastUsed, expires)
		}

		// Last recorded over an hour ago: the use is recorded, and only an
		// agent session's expiry slides.
		set(id, time.Now().Add(-2*time.Hour), marker)
		if _, err := ValidateSession(t.Context(), database, token); err != nil {
			t.Fatal(err)
		}
		lastUsed, expires := sessionTimes(t, database, id)
		if !near(lastUsed, time.Now()) {
			t.Fatalf("%s: last used = %v, want now", tt.kind, lastUsed)
		}
		if tt.slide && !near(expires, time.Now().Add(AgentSessionTTL)) || !tt.slide && !expires.Equal(marker) {
			t.Fatalf("%s: expires = %v after a recorded use", tt.kind, expires)
		}
	}
}

func TestLoginSessionKeepsOneSessionPerDevice(t *testing.T) {
	database := dbtest.SQLite(t)
	user, err := UpsertUserByEmail(t.Context(), database, "devices@example.invalid", "Devices")
	if err != nil {
		t.Fatal(err)
	}
	other, err := UpsertUserByEmail(t.Context(), database, "other@example.invalid", "Other")
	if err != nil {
		t.Fatal(err)
	}
	login := func(userID string, s NewSession) (string, []string) {
		t.Helper()
		token, replaced, err := LoginSession(t.Context(), database, userID, s)
		if err != nil {
			t.Fatal(err)
		}
		session, err := ValidateSession(t.Context(), database, token)
		if err != nil {
			t.Fatal(err)
		}
		return session.ID, replaced
	}

	laptop, _ := login(user.ID, NewSession{DeviceName: "Laptop", DeviceID: "device-1"})
	_, _ = login(other.ID, NewSession{DeviceID: "device-1"})
	legacy, _ := login(user.ID, NewSession{})
	_, agentID := insertTestSession(t, database, user.ID, NewSession{Kind: KindAgent, Access: AccessWrite, DeviceName: "Agent"})
	phone, replaced := login(user.ID, NewSession{DeviceName: "Phone", DeviceID: "device-2"})
	if len(replaced) != 0 {
		t.Fatalf("a new device replaced %v", replaced)
	}
	laptopAgain, replaced := login(user.ID, NewSession{DeviceName: "Laptop", DeviceID: "device-1", IP: "192.0.2.1", UserAgent: "test"})
	if !slices.Equal(replaced, []string{laptop}) {
		t.Fatalf("signing the laptop in again replaced %v, want [%s]", replaced, laptop)
	}

	sessions, err := ListSessions(t.Context(), database, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range sessions {
		got = append(got, s.ID)
	}
	slices.Sort(got)
	want := []string{legacy, agentID, phone, laptopAgain}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("sessions = %v, want %v", got, want)
	}
	again, err := GetSession(t.Context(), database, user.ID, laptopAgain)
	if err != nil || again.Kind != KindDevice || again.Access != AccessFull || *again.DeviceName != "Laptop" ||
		*again.IP != "192.0.2.1" || again.UserAgent != "test" {
		t.Fatalf("GetSession() = %#v, %v", again, err)
	}
	if otherSessions, err := ListSessions(t.Context(), database, other.ID); err != nil || len(otherSessions) != 1 {
		t.Fatalf("another user's session on the same device id = %#v, %v", otherSessions, err)
	}
}
