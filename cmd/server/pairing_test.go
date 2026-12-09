package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/go-chi/chi/v5"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"futo-notes-server/internal/auth"
	"futo-notes-server/internal/blobframe"
	"futo-notes-server/internal/blobs"
	"futo-notes-server/internal/clientip"
	"futo-notes-server/internal/config"
	"futo-notes-server/internal/db"
	"futo-notes-server/internal/dbtest"
	"futo-notes-server/internal/events"
	"futo-notes-server/internal/syncapi"
)

const (
	inviteInvalidBody    = "{\"code\":\"invite_invalid\",\"error\":\"invite is not valid\"}\n"
	forbiddenAccessBody  = "{\"code\":\"forbidden_for_access\",\"error\":\"this session can't do that\"}\n"
	invalidSessionBody   = "{\"code\":\"invalid_session\",\"error\":\"session expired or invalid\"}\n"
	jsonNotFoundBody     = "{\"error\":\"not found\"}\n"
	tooManyInvitesBody   = "{\"code\":\"too_many_invites\",\"error\":\"too many pending invites\"}\n"
	sealedKeyPlaceholder = "c2VhbGVkLXZhdWx0LWtleQ"
)

// forEachEngine runs test against SQLite, and against Postgres when
// SERVER_TEST_DATABASE_URL names a scratch database.
func forEachEngine(t *testing.T, test func(t *testing.T, database *db.DB)) {
	t.Run("sqlite", func(t *testing.T) { test(t, dbtest.SQLite(t)) })
	t.Run("postgres", func(t *testing.T) { test(t, dbtest.Postgres(t, "SERVER_TEST_DATABASE_URL")) })
}

type pairingServer struct {
	t        *testing.T
	url      string
	client   *http.Client
	database *db.DB
}

func newPairingServer(t *testing.T, database *db.DB, cfg config.Config) *pairingServer {
	t.Helper()
	cfg.BlobDir = t.TempDir()
	hub := events.NewHub()
	server := httptest.NewServer(routes(cfg, database, &blobs.Store{Dir: cfg.BlobDir}, hub,
		events.NewPublisher(database.Dialect(), hub)))
	t.Cleanup(server.Close)
	return &pairingServer{t: t, url: server.URL, client: serverClient(server), database: database}
}

func newDevPairingServer(t *testing.T, database *db.DB) *pairingServer {
	return newPairingServer(t, database, config.Config{AuthMode: config.AuthModeDev})
}

func (s *pairingServer) do(method, path, body, bearer string) routeTestResponse {
	s.t.Helper()
	return doRequest(s.t, s.client, method, s.url+path, body, bearer, nil)
}

func (s *pairingServer) expect(method, path, body, bearer string, status int, wantBody string) routeTestResponse {
	s.t.Helper()
	response := s.do(method, path, body, bearer)
	if response.StatusCode != status || wantBody != "" && response.Body != wantBody {
		s.t.Fatalf("%s %s = %d %q, want %d %q", method, path, response.StatusCode, response.Body, status, wantBody)
	}
	return response
}

func decodeBody[T any](t *testing.T, response routeTestResponse) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(response.Body), &v); err != nil {
		t.Fatalf("decoding %q: %v", response.Body, err)
	}
	return v
}

// devLogin signs a fresh dev user in, with any extra JSON fields, and
// returns the token and user id. The user is deleted when the test ends.
func (s *pairingServer) devLogin(extra string) (token, userID string) {
	s.t.Helper()
	email := "pairing-" + uuid.NewV7().String() + "@example.invalid"
	return s.login(`{"email":"`+email+`"`+extra+`}`, devLoginPath)
}

func (s *pairingServer) login(body, path string) (token, userID string) {
	s.t.Helper()
	response := s.expect(http.MethodPost, path, body, "", http.StatusOK, "")
	login := decodeBody[struct {
		Token string `json:"token"`
		User  struct {
			ID string `json:"id"`
		} `json:"user"`
	}](s.t, response)
	dbtest.CleanupExec(s.t, s.database, `DELETE FROM users WHERE id = $1`, login.User.ID)
	return login.Token, login.User.ID
}

func newInviteToken(t *testing.T) string {
	t.Helper()
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

type inviteJSON struct {
	ID        string       `json:"id"`
	Access    string       `json:"access"`
	CreatedAt time.Time    `json:"created_at"`
	ExpiresAt time.Time    `json:"expires_at"`
	Status    string       `json:"status"`
	UsedAt    *time.Time   `json:"used_at"`
	Session   *sessionJSON `json:"session"`
}

type sessionJSON struct {
	ID         string    `json:"id"`
	Kind       string    `json:"kind"`
	Access     string    `json:"access"`
	DeviceName *string   `json:"device_name"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	IP         *string   `json:"ip"`
	UserAgent  string    `json:"user_agent"`
	Current    bool      `json:"current"`
}

type redeemJSON struct {
	Token string `json:"token"`
	User  struct {
		ID string `json:"id"`
	} `json:"user"`
	CollectionID string `json:"collection_id"`
	Access       string `json:"access"`
	SealedKey    string `json:"sealed_key"`
}

// keyedCollection returns bearer's vault collection, claiming it and setting
// its key material first when needed, as an app does before it pairs.
func (s *pairingServer) keyedCollection(bearer string) string {
	s.t.Helper()
	claimed := s.do(http.MethodPost, "/api/collections", "", bearer)
	if claimed.StatusCode != http.StatusOK && claimed.StatusCode != http.StatusCreated {
		s.t.Fatalf("claim = %d %q", claimed.StatusCode, claimed.Body)
	}
	id := decodeBody[struct {
		Collection struct {
			ID string `json:"id"`
		} `json:"collection"`
	}](s.t, claimed).Collection.ID
	if key := s.expect(http.MethodGet, "/api/collections/"+id+"/key", "", bearer, http.StatusOK, ""); key.Body == "{\"key\":null}\n" {
		s.expect(http.MethodPut, "/api/collections/"+id+"/key",
			`{"key_salt":"salt","key_kdf":{"name":"argon2id"},"encrypted_vault_key":"vault"}`, bearer, http.StatusOK, "")
	}
	return id
}

func (s *pairingServer) createInvite(bearer, access string) (inviteJSON, string) {
	s.t.Helper()
	token := newInviteToken(s.t)
	response := s.expect(http.MethodPost, "/api/invites",
		`{"collection_id":"`+s.keyedCollection(bearer)+`","token":"`+token+`","access":"`+access+`","sealed_key":"`+sealedKeyPlaceholder+`"}`,
		bearer, http.StatusCreated, "")
	return decodeBody[struct {
		Invite inviteJSON `json:"invite"`
	}](s.t, response).Invite, token
}

func (s *pairingServer) redeem(token, name string) routeTestResponse {
	s.t.Helper()
	return s.do(http.MethodPost, redeemPath, `{"token":"`+token+`","device_name":"`+name+`"}`, "")
}

// pairAgent creates an invite with access and redeems it, returning the
// agent's token and session id.
func (s *pairingServer) pairAgent(bearer, access string) (token, sessionID string) {
	s.t.Helper()
	invite, inviteToken := s.createInvite(bearer, access)
	response := s.redeem(inviteToken, "Test agent")
	if response.StatusCode != http.StatusOK {
		s.t.Fatalf("redeem = %d %q", response.StatusCode, response.Body)
	}
	redeemed := decodeBody[redeemJSON](s.t, response)
	got := decodeBody[struct {
		Invite inviteJSON `json:"invite"`
	}](s.t, s.expect(http.MethodGet, "/api/invites/"+invite.ID, "", bearer, http.StatusOK, "")).Invite
	if got.Session == nil {
		s.t.Fatalf("used invite has no session: %#v", got)
	}
	return redeemed.Token, got.Session.ID
}

func TestPairingCapabilityAndPage(t *testing.T) {
	s := newDevPairingServer(t, dbtest.SQLite(t))
	capability := decodeBody[struct {
		Pairing *struct {
			Version int `json:"version"`
		} `json:"pairing"`
	}](t, s.expect(http.MethodGet, "/", "", "", http.StatusOK, ""))
	if capability.Pairing == nil || capability.Pairing.Version != 1 {
		t.Fatalf("capability pairing = %#v, want version 1", capability.Pairing)
	}

	page := s.expect(http.MethodGet, "/pair/"+newInviteToken(t), "", "", http.StatusOK, "")
	if got := page.Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Fatalf("pair page Content-Type = %q", got)
	}
	for _, want := range []string{"#", "futo-notes init ~/futo-notes",
		`futo-notes auth pair --name "<a name for yourself>" '<the full link, including the part after #>'`} {
		if !strings.Contains(page.Body, want) {
			t.Fatalf("pair page lacks %q:\n%s", want, page.Body)
		}
	}
	// Any token gets the same page: it looks nothing up.
	if other := s.expect(http.MethodGet, "/pair/not-a-token", "", "", http.StatusOK, ""); other.Body != page.Body {
		t.Fatal("pair page depends on the token")
	}
}

func TestPairingFlow(t *testing.T) {
	forEachEngine(t, func(t *testing.T, database *db.DB) {
		s := newDevPairingServer(t, database)
		full, userID := s.devLogin(`,"device_name":"  Laptop  ","device_id":"laptop-1"`)
		collection := decodeBody[struct {
			Collection struct {
				ID string `json:"id"`
			} `json:"collection"`
		}](t, s.expect(http.MethodPost, "/api/collections", "", full, http.StatusCreated, "")).Collection

		before := time.Now()
		invite, token := s.createInvite(full, "write")
		if invite.Access != "write" || invite.Status != "pending" || invite.UsedAt != nil || invite.Session != nil ||
			invite.ExpiresAt.Sub(invite.CreatedAt) != 30*time.Minute || invite.CreatedAt.Before(before.Add(-time.Second)) {
			t.Fatalf("created invite = %#v", invite)
		}

		// Only the token's SHA-256 is stored.
		var tokenHash []byte
		var sealedKey string
		if err := database.QueryRowContext(t.Context(), `SELECT token_hash, sealed_key FROM invites WHERE id = $1`, invite.ID).
			Scan(&tokenHash, &sealedKey); err != nil {
			t.Fatal(err)
		}
		if want := sha256.Sum256([]byte(token)); !slices.Equal(tokenHash, want[:]) || sealedKey != sealedKeyPlaceholder {
			t.Fatalf("stored token_hash %x, sealed_key %q", tokenHash, sealedKey)
		}

		listed := decodeBody[struct {
			Invites []inviteJSON `json:"invites"`
		}](t, s.expect(http.MethodGet, "/api/invites", "", full, http.StatusOK, "")).Invites
		if len(listed) != 1 || listed[0].ID != invite.ID {
			t.Fatalf("pending invites = %#v", listed)
		}

		response := s.do(http.MethodPost, redeemPath, `{"token":"`+token+`","device_name":"  Claude Code  "}`, "invalid-stale-token")
		if response.StatusCode != http.StatusOK {
			t.Fatalf("redeem = %d %q", response.StatusCode, response.Body)
		}
		redeemed := decodeBody[redeemJSON](t, response)
		if redeemed.Token == "" || redeemed.User.ID != userID || redeemed.CollectionID != collection.ID ||
			redeemed.Access != "write" || redeemed.SealedKey != sealedKeyPlaceholder {
			t.Fatalf("redeemed = %#v", redeemed)
		}
		s.expect(http.MethodPost, redeemPath, `{"token":"`+token+`","device_name":"Again"}`, "", http.StatusNotFound, inviteInvalidBody)

		used := decodeBody[struct {
			Invite inviteJSON `json:"invite"`
		}](t, s.expect(http.MethodGet, "/api/invites/"+invite.ID, "", full, http.StatusOK, "")).Invite
		if used.Status != "used" || used.UsedAt == nil || used.Session == nil || used.Session.Kind != "agent" ||
			used.Session.Access != "write" || *used.Session.DeviceName != "Claude Code" || *used.Session.IP != "127.0.0.1" ||
			used.Session.Current || used.Session.ExpiresAt.Sub(used.Session.CreatedAt) != 90*24*time.Hour {
			t.Fatalf("used invite = %#v, session %#v", used, used.Session)
		}
		if pending := s.expect(http.MethodGet, "/api/invites", "", full, http.StatusOK, ""); pending.Body != "{\"invites\":[]}\n" {
			t.Fatalf("pending invites after redeem = %q", pending.Body)
		}

		// The agent works with its token and sees the vault.
		s.expect(http.MethodGet, "/api/collections/"+collection.ID, "", redeemed.Token, http.StatusOK, "")

		sessions := decodeBody[struct {
			Sessions []sessionJSON `json:"sessions"`
		}](t, s.expect(http.MethodGet, "/api/sessions", "", full, http.StatusOK, "")).Sessions
		if len(sessions) != 2 {
			t.Fatalf("sessions = %#v", sessions)
		}
		byKind := map[string]sessionJSON{}
		for _, session := range sessions {
			byKind[session.Kind] = session
		}
		device, agent := byKind["device"], byKind["agent"]
		if !device.Current || device.Access != "full" || *device.DeviceName != "Laptop" || *device.IP != "127.0.0.1" ||
			device.UserAgent != "Go-http-client/1.1" || device.ExpiresAt.Sub(device.CreatedAt) != 7*24*time.Hour {
			t.Fatalf("device session = %#v", device)
		}
		if agent.Current || agent.ID != used.Session.ID {
			t.Fatalf("agent session = %#v", agent)
		}

		s.expect(http.MethodDelete, "/api/sessions/"+agent.ID, "", full, http.StatusNoContent, "")
		s.expect(http.MethodGet, "/api/auth", "", redeemed.Token, http.StatusUnauthorized, invalidSessionBody)
		s.expect(http.MethodDelete, "/api/sessions/"+agent.ID, "", full, http.StatusNotFound, jsonNotFoundBody)
		gone := decodeBody[struct {
			Invite inviteJSON `json:"invite"`
		}](t, s.expect(http.MethodGet, "/api/invites/"+invite.ID, "", full, http.StatusOK, "")).Invite
		if gone.Status != "used" || gone.Session != nil {
			t.Fatalf("invite after its session was removed = %#v", gone)
		}
	})
}

func TestRedeemAnswersEveryInvalidTokenAlike(t *testing.T) {
	forEachEngine(t, func(t *testing.T, database *db.DB) {
		s := newDevPairingServer(t, database)
		full, _ := s.devLogin("")

		_, used := s.createInvite(full, "read")
		if response := s.redeem(used, "First"); response.StatusCode != http.StatusOK {
			t.Fatalf("first redeem = %d %q", response.StatusCode, response.Body)
		}
		cancelledInvite, cancelled := s.createInvite(full, "read")
		s.expect(http.MethodDelete, "/api/invites/"+cancelledInvite.ID, "", full, http.StatusNoContent, "")
		expiredInvite, expired := s.createInvite(full, "write")
		if _, err := database.ExecContext(t.Context(), `UPDATE invites SET expires_at = $2 WHERE id = $1`,
			expiredInvite.ID, db.Timestamp(time.Now().Add(-time.Second))); err != nil {
			t.Fatal(err)
		}

		var first *routeTestResponse
		for name, token := range map[string]string{
			"unknown": newInviteToken(t), "used": used, "cancelled": cancelled, "expired": expired,
			"malformed": "not-a-token", "empty": "",
		} {
			response := s.redeem(token, "Agent")
			if response.StatusCode != http.StatusNotFound || response.Body != inviteInvalidBody {
				t.Fatalf("%s token: redeem = %d %q", name, response.StatusCode, response.Body)
			}
			response.Header.Del("Date")
			response.Header.Del("X-Request-Id")
			if first == nil {
				first = &response
			} else if !(routingResponse{header: response.Header}).equal(routingResponse{header: first.Header}) {
				t.Fatalf("%s token: headers %v differ from %v", name, response.Header, first.Header)
			}
		}
		// The expired and cancelled invites read back as such.
		for id, want := range map[string]string{cancelledInvite.ID: "cancelled", expiredInvite.ID: "expired"} {
			got := decodeBody[struct {
				Invite inviteJSON `json:"invite"`
			}](t, s.expect(http.MethodGet, "/api/invites/"+id, "", full, http.StatusOK, "")).Invite
			if got.Status != want || got.Session != nil {
				t.Fatalf("invite %s = %#v, want %s", id, got, want)
			}
		}

		for _, name := range []string{"", "   ", strings.Repeat("n", 101)} {
			s.expect(http.MethodPost, redeemPath, `{"token":"`+newInviteToken(t)+`","device_name":"`+name+`"}`, "",
				http.StatusBadRequest, "{\"error\":\"device_name must be 1 to 100 characters\"}\n")
		}
	})
}

func TestRedeemIsSingleUseUnderConcurrency(t *testing.T) {
	forEachEngine(t, func(t *testing.T, database *db.DB) {
		s := newDevPairingServer(t, database)
		full, _ := s.devLogin("")
		for round := range 3 {
			_, token := s.createInvite(full, "read")
			const racers = 3
			statuses := make(chan int, racers)
			var wg sync.WaitGroup
			start := make(chan struct{})
			for range racers {
				wg.Go(func() {
					<-start
					statuses <- s.redeem(token, "Racer").StatusCode
				})
			}
			close(start)
			wg.Wait()
			close(statuses)
			var ok, notFound int
			for status := range statuses {
				switch status {
				case http.StatusOK:
					ok++
				case http.StatusNotFound:
					notFound++
				default:
					t.Fatalf("round %d: redeem status %d", round, status)
				}
			}
			if ok != 1 || notFound != racers-1 {
				t.Fatalf("round %d: %d redeems succeeded and %d failed, want exactly one success", round, ok, notFound)
			}
		}
		var agents int
		if err := database.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions s JOIN invites i ON i.session_id = s.id
			WHERE s.kind = 'agent' AND i.user_id = (SELECT user_id FROM sessions WHERE access_token_hash = $1)`,
			hashOf(full)).Scan(&agents); err != nil {
			t.Fatal(err)
		}
		if agents != 3 {
			t.Fatalf("agent sessions = %d, want one per invite", agents)
		}
	})
}

func hashOf(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

func TestRedeemIsRateLimitedPerAddress(t *testing.T) {
	s := newDevPairingServer(t, dbtest.SQLite(t))
	for attempt := 1; attempt <= 10; attempt++ {
		if response := s.redeem(newInviteToken(t), "Guesser"); response.StatusCode != http.StatusNotFound {
			t.Fatalf("attempt %d = %d %q", attempt, response.StatusCode, response.Body)
		}
	}
	response := s.expect(http.MethodPost, redeemPath, `{"token":"x","device_name":"Guesser"}`, "",
		http.StatusTooManyRequests, "{\"error\":\"too many requests\"}\n")
	if response.Header.Get("Retry-After") == "" {
		t.Fatal("429 has no Retry-After")
	}
}

// TestTrustedProxyForwardsTheClientAddress runs the server behind a trusted
// proxy (the test client, on loopback): the redeem limit counts each
// forwarded client apart, and the session records the forwarded address.
// Without TRUSTED_PROXIES the header is ignored.
func TestTrustedProxyForwardsTheClientAddress(t *testing.T) {
	redeemFrom := func(s *pairingServer, token, forwardedFor string) routeTestResponse {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.url+redeemPath,
			strings.NewReader(`{"token":"`+token+`","device_name":"Proxied agent"}`))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("X-Forwarded-For", forwardedFor)
		response, err := s.client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return routeTestResponse{StatusCode: response.StatusCode, Body: string(body)}
	}

	proxies, err := clientip.ParseProxies("127.0.0.1, ::1")
	if err != nil {
		t.Fatal(err)
	}
	s := newPairingServer(t, dbtest.SQLite(t), config.Config{AuthMode: config.AuthModeDev, TrustedProxies: proxies})
	for attempt := 1; attempt <= 10; attempt++ {
		if response := redeemFrom(s, newInviteToken(t), "198.51.100.1, 203.0.113.7"); response.StatusCode != http.StatusNotFound {
			t.Fatalf("attempt %d = %d %q", attempt, response.StatusCode, response.Body)
		}
	}
	if response := redeemFrom(s, newInviteToken(t), "203.0.113.7"); response.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("11th attempt from one client = %d, want 429", response.StatusCode)
	}
	full, _ := s.devLogin("")
	_, inviteToken := s.createInvite(full, "read")
	if response := redeemFrom(s, inviteToken, "203.0.113.8"); response.StatusCode != http.StatusOK {
		t.Fatalf("redeem from another client = %d %q, want 200", response.StatusCode, response.Body)
	}
	sessions := decodeBody[struct {
		Sessions []sessionJSON `json:"sessions"`
	}](t, s.expect(http.MethodGet, "/api/sessions", "", full, http.StatusOK, "")).Sessions
	if !slices.ContainsFunc(sessions, func(s sessionJSON) bool { return s.Kind == "agent" && s.IP != nil && *s.IP == "203.0.113.8" }) {
		t.Fatalf("sessions = %#v, want the agent at the forwarded address", sessions)
	}

	direct := newDevPairingServer(t, dbtest.SQLite(t))
	full, _ = direct.devLogin("")
	_, inviteToken = direct.createInvite(full, "read")
	if response := redeemFrom(direct, inviteToken, "203.0.113.8"); response.StatusCode != http.StatusOK {
		t.Fatalf("redeem = %d %q", response.StatusCode, response.Body)
	}
	sessions = decodeBody[struct {
		Sessions []sessionJSON `json:"sessions"`
	}](t, direct.expect(http.MethodGet, "/api/sessions", "", full, http.StatusOK, "")).Sessions
	if !slices.ContainsFunc(sessions, func(s sessionJSON) bool { return s.Kind == "agent" && s.IP != nil && *s.IP == "127.0.0.1" }) {
		t.Fatalf("sessions = %#v, want the agent at the peer address", sessions)
	}
}

func TestInviteCreateValidationLimitAndCancel(t *testing.T) {
	forEachEngine(t, func(t *testing.T, database *db.DB) {
		s := newDevPairingServer(t, database)
		full, _ := s.devLogin("")
		token := newInviteToken(t)
		// Before the vault has key material an agent could not open it.
		claimed := decodeBody[struct {
			Collection struct {
				ID string `json:"id"`
			} `json:"collection"`
		}](t, s.expect(http.MethodPost, "/api/collections", "", full, http.StatusCreated, "")).Collection.ID
		keyless := `{"collection_id":"` + claimed + `","token":"` + token + `","access":"read","sealed_key":"k"}`
		s.expect(http.MethodPost, "/api/invites", keyless, full, http.StatusConflict,
			"{\"code\":\"vault_key_missing\",\"error\":\"the collection has no vault key yet\"}\n")
		collection := `"collection_id":"` + s.keyedCollection(full) + `",`
		for body, want := range map[string]string{
			`not json`: "invalid json",
			`{"token":"` + token + `","access":"read","sealed_key":"k"}`:                                                   "collection_id is required",
			`{` + collection + `"token":"short","access":"read","sealed_key":"k"}`:                                         "invalid token",
			`{` + collection + `"token":"` + token[:42] + `=","access":"read","sealed_key":"k"}`:                           "invalid token",
			`{` + collection + `"token":"` + token + `","access":"full","sealed_key":"k"}`:                                 "invalid access",
			`{` + collection + `"token":"` + token + `","sealed_key":"k"}`:                                                 "invalid access",
			`{` + collection + `"token":"` + token + `","access":"read","sealed_key":""}`:                                  "invalid sealed_key",
			`{` + collection + `"token":"` + token + `","access":"read","sealed_key":"` + strings.Repeat("k", 1025) + `"}`: "invalid sealed_key",
		} {
			s.expect(http.MethodPost, "/api/invites", body, full, http.StatusBadRequest, "{\"error\":\""+want+"\"}\n")
		}
		// Another user's collection, or none, is not found; nothing is
		// created for it.
		other, _ := s.devLogin("")
		for _, id := range []string{s.keyedCollection(other), uuid.NewV7().String(), "not-a-uuid"} {
			s.expect(http.MethodPost, "/api/invites", `{"collection_id":"`+id+`","token":"`+token+`","access":"read","sealed_key":"k"}`,
				full, http.StatusNotFound, jsonNotFoundBody)
		}

		var ids []string
		for range 10 {
			invite, _ := s.createInvite(full, "read")
			ids = append(ids, invite.ID)
		}
		s.expect(http.MethodPost, "/api/invites", `{`+collection+`"token":"`+token+`","access":"read","sealed_key":"k"}`, full,
			http.StatusConflict, tooManyInvitesBody)
		listed := decodeBody[struct {
			Invites []inviteJSON `json:"invites"`
		}](t, s.expect(http.MethodGet, "/api/invites", "", full, http.StatusOK, "")).Invites
		var listedIDs []string
		for _, invite := range listed {
			listedIDs = append(listedIDs, invite.ID)
		}
		want := slices.Clone(ids)
		slices.Reverse(want)
		if !slices.Equal(listedIDs, want) {
			t.Fatalf("pending invites = %v, want newest first %v", listedIDs, want)
		}

		// Cancelling frees a slot; cancelling again, or an unknown id, is
		// answered as the contract says.
		s.expect(http.MethodDelete, "/api/invites/"+ids[0], "", full, http.StatusNoContent, "")
		s.expect(http.MethodDelete, "/api/invites/"+ids[0], "", full, http.StatusNoContent, "")
		s.expect(http.MethodDelete, "/api/invites/"+uuid.NewV7().String(), "", full, http.StatusNotFound, jsonNotFoundBody)
		s.expect(http.MethodDelete, "/api/invites/not-a-uuid", "", full, http.StatusNotFound, jsonNotFoundBody)
		s.createInvite(full, "write")
	})
}

func TestOtherUsersInvitesAndSessionsAreNotFound(t *testing.T) {
	forEachEngine(t, func(t *testing.T, database *db.DB) {
		s := newDevPairingServer(t, database)
		alice, _ := s.devLogin("")
		bob, _ := s.devLogin("")
		invite, _ := s.createInvite(alice, "read")
		_, aliceAgent := s.pairAgent(alice, "write")
		aliceSessions := decodeBody[struct {
			Sessions []sessionJSON `json:"sessions"`
		}](t, s.expect(http.MethodGet, "/api/sessions", "", alice, http.StatusOK, "")).Sessions

		s.expect(http.MethodGet, "/api/invites/"+invite.ID, "", bob, http.StatusNotFound, jsonNotFoundBody)
		s.expect(http.MethodDelete, "/api/invites/"+invite.ID, "", bob, http.StatusNotFound, jsonNotFoundBody)
		for _, session := range aliceSessions {
			s.expect(http.MethodDelete, "/api/sessions/"+session.ID, "", bob, http.StatusNotFound, jsonNotFoundBody)
		}
		if listed := s.expect(http.MethodGet, "/api/invites", "", bob, http.StatusOK, ""); listed.Body != "{\"invites\":[]}\n" {
			t.Fatalf("bob's invites = %q", listed.Body)
		}
		bobSessions := decodeBody[struct {
			Sessions []sessionJSON `json:"sessions"`
		}](t, s.expect(http.MethodGet, "/api/sessions", "", bob, http.StatusOK, "")).Sessions
		if len(bobSessions) != 1 || !bobSessions[0].Current {
			t.Fatalf("bob's sessions = %#v", bobSessions)
		}
		// Alice's invite is still pending and her agent still connected.
		got := decodeBody[struct {
			Invite inviteJSON `json:"invite"`
		}](t, s.expect(http.MethodGet, "/api/invites/"+invite.ID, "", alice, http.StatusOK, "")).Invite
		if got.Status != "pending" {
			t.Fatalf("alice's invite = %#v", got)
		}
		if after := decodeBody[struct {
			Sessions []sessionJSON `json:"sessions"`
		}](t, s.expect(http.MethodGet, "/api/sessions", "", alice, http.StatusOK, "")).Sessions; len(after) != 2 || !slices.ContainsFunc(after, func(s sessionJSON) bool { return s.ID == aliceAgent }) {
			t.Fatalf("alice's sessions after bob's attempts = %#v", after)
		}
	})
}

// openEventStream opens a sync event stream with token and waits for its
// ready event. The returned channel closes when the stream ends.
func openEventStream(t *testing.T, s *pairingServer, token string) <-chan struct{} {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url+"/api/sync/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := s.client.Do(request)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	reader := bufio.NewReader(response.Body)
	if line, err := reader.ReadString('\n'); response.StatusCode != http.StatusOK || err != nil || line != "event: ready\n" {
		cancel()
		response.Body.Close()
		t.Fatalf("sync events = %d, first line %q %v", response.StatusCode, line, err)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for {
			if _, err := reader.ReadString('\n'); err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		response.Body.Close()
		<-ended
	})
	return ended
}

func TestRemovingASessionEndsItsStream(t *testing.T) {
	forEachEngine(t, func(t *testing.T, database *db.DB) {
		s := newDevPairingServer(t, database)
		full, _ := s.devLogin("")
		agentToken, agentID := s.pairAgent(full, "read")
		otherToken, _ := s.pairAgent(full, "read")
		agentStream := openEventStream(t, s, agentToken)
		otherStream := openEventStream(t, s, otherToken)

		s.expect(http.MethodDelete, "/api/sessions/"+strings.ToUpper(agentID), "", full, http.StatusNoContent, "")
		select {
		case <-agentStream:
		case <-time.After(2 * time.Second):
			t.Fatal("the removed session's sync stream is still open")
		}
		select {
		case <-otherStream:
			t.Fatal("removing one session ended another's stream")
		case <-time.After(200 * time.Millisecond):
		}
		s.expect(http.MethodGet, "/api/auth", "", agentToken, http.StatusUnauthorized, invalidSessionBody)
		s.expect(http.MethodGet, "/api/sync/events", "", agentToken, http.StatusUnauthorized, invalidSessionBody)
	})
}

func TestLoginKeepsOneSessionPerDevice(t *testing.T) {
	s := newPairingServer(t, dbtest.SQLite(t), config.Config{AuthMode: config.AuthModePassword, Password: "pw"})
	login := func(extra string) string {
		token, _ := s.login(`{"password":"pw"`+extra+`}`, passwordLoginPath)
		return token
	}
	first := login(`,"device_name":"Phone","device_id":"phone-1"`)
	stream := openEventStream(t, s, first)
	second := login(`,"device_name":"Phone","device_id":"phone-1"`)
	select {
	case <-stream:
	case <-time.After(2 * time.Second):
		t.Fatal("the replaced session's sync stream is still open")
	}
	s.expect(http.MethodGet, "/api/auth", "", first, http.StatusUnauthorized, invalidSessionBody)
	login(`,"device_name":"Tablet","device_id":"tablet-1"`)
	login("") // an app that predates device identity
	s.pairAgent(second, "read")

	sessions := decodeBody[struct {
		Sessions []sessionJSON `json:"sessions"`
	}](t, s.expect(http.MethodGet, "/api/sessions", "", second, http.StatusOK, "")).Sessions
	var names []string
	for _, session := range sessions {
		name := "<none>"
		if session.DeviceName != nil {
			name = *session.DeviceName
		}
		names = append(names, session.Kind+":"+name)
	}
	slices.Sort(names)
	if want := []string{"agent:Test agent", "device:<none>", "device:Phone", "device:Tablet"}; !slices.Equal(names, want) {
		t.Fatalf("sessions = %v, want %v", names, want)
	}

	for body, want := range map[string]string{
		`{"password":"pw","device_name":"` + strings.Repeat("n", 101) + `"}`: "device_name is too long",
		`{"password":"pw","device_id":"` + strings.Repeat("i", 101) + `"}`:   "device_id is too long",
	} {
		s.expect(http.MethodPost, passwordLoginPath, body, "", http.StatusBadRequest, "{\"error\":\""+want+"\"}\n")
	}
}

// TestConcurrentLoginsKeepOneSessionPerDevice signs one device in several
// times at once: of all the tokens handed out, exactly one stays valid, on
// PostgreSQL also when the database's default isolation is repeatable read.
func TestConcurrentLoginsKeepOneSessionPerDevice(t *testing.T) {
	// race signs the device in racers times at once, 5 times over, with
	// login, and checks one session survives each round.
	race := func(t *testing.T, s *pairingServer, userID string, login func() (string, error)) {
		for round := range 5 {
			const racers = 8
			tokens := make(chan string, racers)
			var wg sync.WaitGroup
			start := make(chan struct{})
			for range racers {
				wg.Go(func() {
					<-start
					token, err := login()
					if err != nil {
						t.Errorf("round %d: login: %v", round, err)
						return
					}
					tokens <- token
				})
			}
			close(start)
			wg.Wait()
			close(tokens)
			valid := 0
			for token := range tokens {
				if s.do(http.MethodGet, "/api/auth", "", token).StatusCode == http.StatusOK {
					valid++
				}
			}
			var sessions int
			if err := s.database.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions WHERE user_id = $1 AND device_id = 'phone-1'`,
				userID).Scan(&sessions); err != nil {
				t.Fatal(err)
			}
			if valid != 1 || sessions != 1 {
				t.Fatalf("round %d: %d tokens valid, %d sessions for the device, want 1 and 1", round, valid, sessions)
			}
		}
	}
	forEachEngine(t, func(t *testing.T, database *db.DB) {
		s := newDevPairingServer(t, database)
		_, userID := s.devLogin("")
		var email string
		if err := database.QueryRowContext(t.Context(), `SELECT email FROM users WHERE id = $1`, userID).Scan(&email); err != nil {
			t.Fatal(err)
		}
		body := `{"email":"` + email + `","device_name":"Phone","device_id":"phone-1"}`
		race(t, s, userID, func() (string, error) {
			response := s.do(http.MethodPost, devLoginPath, body, "")
			if response.StatusCode != http.StatusOK {
				return "", fmt.Errorf("%d %q", response.StatusCode, response.Body)
			}
			var login struct {
				Token string `json:"token"`
			}
			err := json.Unmarshal([]byte(response.Body), &login)
			return login.Token, err
		})
	})
	// The session logic itself, not the dev login route around it: that
	// route's user upsert is a separate statement a repeatable read default
	// can fail on its own.
	t.Run("postgres repeatable read", func(t *testing.T) {
		url := dbtest.PostgresURL(t, "SERVER_TEST_DATABASE_URL")
		separator := "?"
		if strings.Contains(url, "?") {
			separator = "&"
		}
		database := dbtest.OpenPostgres(t, url+separator+"default_transaction_isolation=repeatable%20read")
		var isolation string
		if err := database.QueryRowContext(t.Context(), `SHOW transaction_isolation`).Scan(&isolation); err != nil || isolation != "repeatable read" {
			t.Fatalf("transaction_isolation = %q, %v", isolation, err)
		}
		s := newDevPairingServer(t, database)
		_, userID := s.devLogin("")
		race(t, s, userID, func() (string, error) {
			token, _, err := auth.LoginSession(t.Context(), database, userID, auth.NewSession{DeviceName: "Phone", DeviceID: "phone-1"})
			return token, err
		})
	})
}

// accessCase is one /api route and the least access the contract gives it.
type accessCase struct {
	method, pattern string
	need            string
}

// contractAccess is the access table of the agent pairing contract, written
// out independently of routeAccess.
var contractAccess = []accessCase{
	{"GET", "/api/auth", "read"},
	{"GET", "/api/collections", "read"},
	{"GET", "/api/collections/{id}", "read"},
	{"GET", "/api/collections/{id}/key", "read"},
	{"GET", "/api/collections/{id}/objects", "read"},
	{"GET", "/api/collections/{id}/objects/{objectId}", "read"},
	{"GET", "/api/collections/{id}/create-mutations/{mutationId}", "read"},
	{"POST", "/api/blobs/batch", "read"},
	{"GET", "/api/blobs/{userId}/{blobId}", "read"},
	{"GET", "/api/sync/events", "read"},
	{"POST", "/api/collections", "write"},
	{"POST", "/api/collections/{id}/objects", "write"},
	{"PUT", "/api/collections/{id}/objects/{objectId}", "write"},
	{"DELETE", "/api/collections/{id}/objects/{objectId}", "write"},
	{"POST", "/api/collections/{id}/blob-objects", "write"},
	{"PUT", "/api/collections/{id}/blob-objects/{objectId}", "write"},
	{"POST", "/api/collections/{id}/blob-objects/batch", "write"},
	{"POST", "/api/blobs", "write"},
	{"DELETE", "/api/blobs/{userId}/{blobId}", "write"},
	{"PUT", "/api/collections/{id}/key", "full"},
	{"DELETE", "/api/collections/{id}", "full"},
	{"POST", "/api/invites", "full"},
	{"GET", "/api/invites", "full"},
	{"GET", "/api/invites/{id}", "full"},
	{"DELETE", "/api/invites/{id}", "full"},
	{"GET", "/api/sessions", "full"},
	{"DELETE", "/api/sessions/{id}", "full"},
	// Last, since it ends the session.
	{"POST", "/api/auth/logout", "read"},
}

func TestAgentAccessIsEnforced(t *testing.T) {
	rank := map[string]int{"read": 1, "write": 2, "full": 3}
	forEachEngine(t, func(t *testing.T, database *db.DB) {
		for _, access := range []string{"read", "write"} {
			t.Run(access, func(t *testing.T) {
				s := newDevPairingServer(t, database)
				full, userID := s.devLogin("")
				collection := decodeBody[struct {
					Collection struct {
						ID string `json:"id"`
					} `json:"collection"`
				}](t, s.expect(http.MethodPost, "/api/collections", "", full, http.StatusCreated, "")).Collection
				agent, agentID := s.pairAgent(full, access)
				invite, _ := s.createInvite(full, "read")
				params := strings.NewReplacer(
					"{id}", collection.ID, "{objectId}", uuid.NewV7().String(), "{mutationId}", uuid.NewV7().String(),
					"{userId}", userID, "{blobId}", uuid.NewV7().String())
				for _, c := range contractAccess {
					path := params.Replace(c.pattern)
					switch {
					case strings.HasPrefix(c.pattern, "/api/invites/"):
						path = "/api/invites/" + invite.ID
					case strings.HasPrefix(c.pattern, "/api/sessions/"):
						path = "/api/sessions/" + agentID
					}
					status := agentRequestStatus(t, s, c.method, path, agent)
					denied := status == http.StatusForbidden
					if rank[c.need] > rank[access] {
						if !denied {
							t.Errorf("%s agent: %s %s = %d, want 403", access, c.method, c.pattern, status)
						}
					} else if denied {
						t.Errorf("%s agent: %s %s = 403, want allowed", access, c.method, c.pattern)
					}
				}
				// Nothing the agent was refused happened.
				s.expect(http.MethodGet, "/api/collections/"+collection.ID, "", full, http.StatusOK, "")
				got := decodeBody[struct {
					Invite inviteJSON `json:"invite"`
				}](t, s.expect(http.MethodGet, "/api/invites/"+invite.ID, "", full, http.StatusOK, "")).Invite
				if got.Status != "pending" {
					t.Fatalf("invite after the agent's attempts = %#v", got)
				}
				// Logout ended the agent's own session.
				s.expect(http.MethodGet, "/api/auth", "", agent, http.StatusUnauthorized, invalidSessionBody)
			})
		}
	})
}

// agentRequestStatus sends method path with token and returns the status,
// checking a 403's body. A sync event stream is closed once it answers.
func agentRequestStatus(t *testing.T, s *pairingServer, method, path, token string) int {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, s.url+path, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response, err := s.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusForbidden {
		var body strings.Builder
		if _, err := bufio.NewReader(response.Body).WriteTo(&body); err != nil || body.String() != forbiddenAccessBody {
			t.Fatalf("%s %s: 403 body %q, %v", method, path, body.String(), err)
		}
	}
	return response.StatusCode
}

func TestEveryAPIRouteDeclaresItsAccess(t *testing.T) {
	database := dbtest.SQLite(t)
	registered := map[string]bool{}
	for _, mode := range []config.AuthMode{config.AuthModeDev, config.AuthModePassword} {
		hub := events.NewHub()
		cfg := config.Config{AuthMode: mode, Password: "pw", DevUI: true, BlobDir: t.TempDir()}
		router := routes(cfg, database, &blobs.Store{Dir: cfg.BlobDir}, hub, events.NewPublisher(database.Dialect(), hub))
		err := chi.Walk(router.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			if !strings.HasPrefix(route, "/api/") {
				return nil
			}
			if method == http.MethodHead {
				method = http.MethodGet
			}
			key := method + " " + route
			registered[key] = true
			if _, ok := routeAccess[key]; !ok {
				t.Errorf("%s has no entry in routeAccess: decide the least access it needs", key)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for key := range routeAccess {
		if !registered[key] {
			t.Errorf("routeAccess lists %s, which no route serves", key)
		}
	}
	for _, c := range contractAccess {
		if got := routeAccess[c.method+" "+c.pattern]; string(got) != c.need {
			t.Errorf("routeAccess[%s %s] = %q, contract says %q", c.method, c.pattern, got, c.need)
		}
	}
}

// TestPairingLinkTokenStaysOutOfLogs fetches a pairing link, and spellings of
// it that do not route, and finds the token in no log line.
func TestPairingLinkTokenStaysOutOfLogs(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Logger
	log.Logger = zerolog.New(&logs)
	t.Cleanup(func() { log.Logger = previous })
	s := newDevPairingServer(t, dbtest.SQLite(t))
	token := newInviteToken(t)
	s.expect(http.MethodGet, "/pair/"+token, "", "", http.StatusOK, "")
	s.do(http.MethodGet, "/PAIR/"+token, "", "")
	s.do(http.MethodPost, "/pair/"+token, "", "")
	if strings.Contains(logs.String(), token) || !strings.Contains(logs.String(), "/pair/[redacted]") {
		t.Fatalf("logs:\n%s", logs.String())
	}
}

// TestStreamOfADeletedSessionEndsAtOnce opens the event stream for a session
// deleted between its authentication and its subscription, which the hub's
// end-of-session signal has already passed: the stream ends before ready.
func TestStreamOfADeletedSessionEndsAtOnce(t *testing.T) {
	forEachEngine(t, func(t *testing.T, database *db.DB) {
		s := newDevPairingServer(t, database)
		full, _ := s.devLogin("")
		_, sessionID := s.pairAgent(full, "read")
		s.expect(http.MethodDelete, "/api/sessions/"+sessionID, "", full, http.StatusNoContent, "")

		deleted := &auth.Session{ID: sessionID, User: auth.User{ID: "u"}, Kind: auth.KindAgent, Access: auth.AccessRead}
		request := httptest.NewRequestWithContext(syncapi.WithSession(t.Context(), deleted), http.MethodGet, "/api/sync/events", nil)
		recorder := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			handleSyncEvents(database, events.NewHub())(recorder, request)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the stream of a deleted session stayed open")
		}
		if strings.Contains(recorder.Body.String(), "ready") {
			t.Fatalf("the stream of a deleted session got %q", recorder.Body.String())
		}
	})
}

// TestAgentTokensAreUnknownToOlderServers looks an agent's token up the way a
// server from before agent sessions does, by the plain SHA-256 of the token,
// and finds nothing, so a rolling deploy or rollback cannot treat it as a
// full session; and its session never counts as a recent sign-in.
func TestAgentTokensAreUnknownToOlderServers(t *testing.T) {
	forEachEngine(t, func(t *testing.T, database *db.DB) {
		s := newDevPairingServer(t, database)
		full, _ := s.devLogin("")
		agent, sessionID := s.pairAgent(full, "read")
		if !strings.HasPrefix(agent, auth.AgentTokenPrefix) || strings.HasPrefix(full, auth.AgentTokenPrefix) {
			t.Fatalf("agent token %q, login token %q", agent, full)
		}
		var found int
		if err := database.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions WHERE access_token_hash = $1`,
			hashOf(agent)).Scan(&found); err != nil || found != 0 {
			t.Fatalf("plain-hash lookup of the agent token found %d rows, %v", found, err)
		}
		// An old server's lookup is the SHA-256 of any string a client
		// sends, so the agent's hash may not even be SHA-256-sized.
		if err := database.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions WHERE id = $1 AND length(access_token_hash) = 32`,
			sessionID).Scan(&found); err != nil || found != 0 {
			t.Fatalf("the agent's token is stored as a 32-byte hash an old server can look up (%d rows, %v)", found, err)
		}
		if err := database.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions WHERE access_token_hash = $1`,
			hashOf(full)).Scan(&found); err != nil || found != 1 {
			t.Fatalf("plain-hash lookup of the login token found %d rows, %v", found, err)
		}
		var authenticatedAt db.Time
		if err := database.QueryRowContext(t.Context(), `SELECT authenticated_at FROM sessions WHERE id = $1`,
			sessionID).Scan(&authenticatedAt); err != nil || !authenticatedAt.Equal(time.Unix(0, 0)) {
			t.Fatalf("agent authenticated_at = %v, %v, want the epoch", authenticatedAt.Time, err)
		}
		s.expect(http.MethodGet, "/api/auth", "", agent, http.StatusOK, "")
	})
}

// createBlobObject creates an object holding blob in collection as bearer
// and returns its id and blob key.
func (s *pairingServer) createBlobObject(bearer, collection, blob string) (objectID, blobKey string) {
	s.t.Helper()
	created := decodeBody[struct {
		Object struct {
			ID      string `json:"id"`
			BlobKey string `json:"blob_key"`
		} `json:"object"`
	}](s.t, s.expect(http.MethodPost, "/api/collections/"+collection+"/blob-objects", blob, bearer, http.StatusCreated, ""))
	return created.Object.ID, created.Object.BlobKey
}

// openChangeStream opens a sync event stream with token, waits for ready,
// and returns the stream's later lines.
func openChangeStream(t *testing.T, s *pairingServer, token string) <-chan string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url+"/api/sync/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := s.client.Do(request)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	reader := bufio.NewReader(response.Body)
	if line, err := reader.ReadString('\n'); response.StatusCode != http.StatusOK || err != nil || line != "event: ready\n" {
		cancel()
		response.Body.Close()
		t.Fatalf("sync events = %d, first line %q %v", response.StatusCode, line, err)
	}
	lines := make(chan string, 64)
	go func() {
		defer close(lines)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			lines <- line
		}
	}()
	t.Cleanup(func() {
		cancel()
		response.Body.Close()
		for range lines {
		}
	})
	return lines
}

// TestAgentIsScopedToItsCollection pairs a write agent with the second of an
// account's two collections: it sees, syncs, streams and reads the blobs of
// that collection only, and its session ends when the collection is deleted.
// A vault deleted and then created again does not bring the agent back.
func TestAgentIsScopedToItsCollection(t *testing.T) {
	forEachEngine(t, func(t *testing.T, database *db.DB) {
		t.Run("two collections", func(t *testing.T) {
			s := newDevPairingServer(t, database)
			full, userID := s.devLogin("")
			first := s.keyedCollection(full)
			second := s.secondCollection(full, userID)
			firstObject, firstBlob := s.createBlobObject(full, first, "first ciphertext")
			_, secondBlob := s.createBlobObject(full, second, "second ciphertext")

			inviteToken := newInviteToken(t)
			s.expect(http.MethodPost, "/api/invites", `{"collection_id":"`+second+`","token":"`+inviteToken+
				`","access":"write","sealed_key":"`+sealedKeyPlaceholder+`"}`, full, http.StatusCreated, "")
			redeemed := decodeBody[redeemJSON](t, s.expect(http.MethodPost, redeemPath,
				`{"token":"`+inviteToken+`","device_name":"Scoped agent"}`, "", http.StatusOK, ""))
			if redeemed.CollectionID != second {
				t.Fatalf("redeemed collection %q, want %q", redeemed.CollectionID, second)
			}
			agent := redeemed.Token

			type collectionsJSON struct {
				Collections []struct {
					ID string `json:"id"`
				} `json:"collections"`
			}
			listed := decodeBody[collectionsJSON](t, s.expect(http.MethodGet, "/api/collections", "", agent, http.StatusOK, ""))
			if len(listed.Collections) != 1 || listed.Collections[0].ID != second {
				t.Fatalf("agent lists %#v, want only %s", listed.Collections, second)
			}
			claimed := decodeBody[struct {
				Collection struct {
					ID string `json:"id"`
				} `json:"collection"`
			}](t, s.expect(http.MethodPost, "/api/collections", "", agent, http.StatusOK, ""))
			if claimed.Collection.ID != second {
				t.Fatalf("agent claims %s, want %s", claimed.Collection.ID, second)
			}

			for _, c := range []struct{ method, path, body string }{
				{http.MethodGet, "/api/collections/" + first, ""},
				{http.MethodGet, "/api/collections/" + strings.ToUpper(first) + "/key", ""},
				{http.MethodGet, "/api/collections/" + first + "/objects", ""},
				{http.MethodGet, "/api/collections/" + first + "/objects/" + firstObject, ""},
				{http.MethodGet, "/api/collections/" + first + "/create-mutations/" + uuid.NewV7().String(), ""},
				{http.MethodPost, "/api/collections/" + first + "/blob-objects", "agent ciphertext"},
				{http.MethodPut, "/api/collections/" + first + "/blob-objects/" + firstObject + "?version=1", "agent ciphertext"},
				{http.MethodDelete, "/api/collections/" + first + "/objects/" + firstObject + "?version=1", ""},
			} {
				s.expect(c.method, c.path, c.body, agent, http.StatusForbidden, forbiddenAccessBody)
			}
			s.expect(http.MethodGet, "/api/blobs/"+firstBlob, "", agent, http.StatusNotFound, jsonNotFoundBody)
			s.expect(http.MethodGet, "/api/blobs/"+secondBlob, "", agent, http.StatusOK, "second ciphertext")
			s.createBlobObject(agent, second, "agent ciphertext")

			// The owner's write to the other collection never reaches the
			// agent's stream; one to its own does. Only SQLite publishes to
			// the hub in process: this harness runs no Postgres listener.
			var changes <-chan string
			if database.Dialect().Engine() == db.SQLite {
				changes = openChangeStream(t, s, agent)
			}
			s.createBlobObject(full, first, "unseen")
			s.createBlobObject(full, second, "seen")
			deadline := time.After(5 * time.Second)
			for seen := changes == nil; !seen; {
				select {
				case line, open := <-changes:
					if !open {
						t.Fatal("the agent's stream ended")
					}
					if strings.Contains(line, first) {
						t.Fatalf("the agent's stream carried the other collection: %q", line)
					}
					seen = strings.Contains(line, second)
				case <-deadline:
					t.Fatal("no change event for the agent's collection")
				}
			}

			owner := decodeBody[struct {
				Object struct {
					Deleted bool `json:"deleted"`
				} `json:"object"`
			}](t, s.expect(http.MethodGet, "/api/collections/"+first+"/objects/"+firstObject, "", full, http.StatusOK, ""))
			if owner.Object.Deleted {
				t.Fatal("the agent deleted an object in the other collection")
			}

			s.expect(http.MethodDelete, "/api/collections/"+second, "", full, http.StatusNoContent, "")
			s.expect(http.MethodGet, "/api/auth", "", agent, http.StatusUnauthorized, invalidSessionBody)
		})

		t.Run("deleted then recreated", func(t *testing.T) {
			s := newDevPairingServer(t, database)
			full, _ := s.devLogin("")
			agent, _ := s.pairAgent(full, "write")
			old := s.keyedCollection(full)
			s.expect(http.MethodDelete, "/api/collections/"+old, "", full, http.StatusNoContent, "")
			recreated := s.keyedCollection(full)
			if recreated == old {
				t.Fatal("the vault came back under its old id")
			}
			s.expect(http.MethodGet, "/api/collections", "", agent, http.StatusUnauthorized, invalidSessionBody)
			s.expect(http.MethodPost, "/api/collections/"+recreated+"/blob-objects", "agent ciphertext", agent,
				http.StatusUnauthorized, invalidSessionBody)
		})
	})
}

// TestAgentClaimsAndDeletesOnlyItsCollectionsStagedBlobs stages blobs as the
// owner and as agents of two collections: an agent claims or deletes only a
// blob an agent of its own collection staged, and the owner's staged blob
// stays the owner's.
func TestAgentClaimsAndDeletesOnlyItsCollectionsStagedBlobs(t *testing.T) {
	forEachEngine(t, func(t *testing.T, database *db.DB) {
		s := newDevPairingServer(t, database)
		full, userID := s.devLogin("")
		first := s.keyedCollection(full)
		second := s.secondCollection(full, userID)
		firstAgent, secondAgent := s.pairWith(full, first), s.pairWith(full, second)
		stage := func(bearer string) string {
			return decodeBody[struct {
				Key string `json:"key"`
			}](t, s.expect(http.MethodPost, "/api/blobs", "ciphertext", bearer, http.StatusCreated, "")).Key
		}
		claim := func(bearer, collection, key string) int {
			return s.do(http.MethodPost, "/api/collections/"+collection+"/objects",
				`{"blob_key":"`+key+`","size_bytes":10}`, bearer).StatusCode
		}
		const notStaged = "{\"error\":\"blob is not staged\"}\n"

		owners, seconds := stage(full), stage(secondAgent)
		for _, key := range []string{owners, seconds} {
			s.expect(http.MethodPost, "/api/collections/"+first+"/objects", `{"blob_key":"`+key+`","size_bytes":10}`,
				firstAgent, http.StatusConflict, notStaged)
			s.expect(http.MethodDelete, "/api/blobs/"+key, "", firstAgent, http.StatusNotFound, jsonNotFoundBody)
		}
		s.expect(http.MethodPost, "/api/collections/"+second+"/objects", `{"blob_key":"`+owners+`","size_bytes":10}`,
			secondAgent, http.StatusConflict, notStaged)

		// Each blob is still its stager's to use.
		if status := claim(secondAgent, second, seconds); status != http.StatusCreated {
			t.Fatalf("the agent's claim of its own staged blob = %d", status)
		}
		if status := claim(full, first, owners); status != http.StatusCreated {
			t.Fatalf("the owner's claim of its staged blob = %d", status)
		}
		firsts := stage(firstAgent)
		s.expect(http.MethodDelete, "/api/blobs/"+firsts, "", firstAgent, http.StatusNoContent, "")
	})
}

// secondCollection gives the user owning full a second keyed collection,
// newer than the one keyedCollection claims, as a legacy account can hold.
func (s *pairingServer) secondCollection(full, userID string) string {
	s.t.Helper()
	id := uuid.NewV7().String()
	if _, err := s.database.ExecContext(s.t.Context(), `INSERT INTO collections (id, user_id, created_at) VALUES ($1, $2, $3)`,
		id, userID, db.Timestamp(time.Now().Add(time.Second))); err != nil {
		s.t.Fatal(err)
	}
	s.expect(http.MethodPut, "/api/collections/"+id+"/key",
		`{"key_salt":"salt","key_kdf":{"name":"argon2id"},"encrypted_vault_key":"vault"}`, full, http.StatusOK, "")
	return id
}

// pairWith pairs a write agent with collection as full and returns its token.
func (s *pairingServer) pairWith(full, collection string) string {
	s.t.Helper()
	token := newInviteToken(s.t)
	s.expect(http.MethodPost, "/api/invites", `{"collection_id":"`+collection+`","token":"`+token+
		`","access":"write","sealed_key":"`+sealedKeyPlaceholder+`"}`, full, http.StatusCreated, "")
	return decodeBody[redeemJSON](s.t, s.expect(http.MethodPost, redeemPath,
		`{"token":"`+token+`","device_name":"Paired agent"}`, "", http.StatusOK, "")).Token
}

// TestAgentBatchFetchReportsBadKeysMissing sends an agent's batch fetch keys
// that are malformed, another user's and another collection's beside its own:
// each bad one is a missing frame, in request order, and the batch succeeds.
func TestAgentBatchFetchReportsBadKeysMissing(t *testing.T) {
	forEachEngine(t, func(t *testing.T, database *db.DB) {
		s := newDevPairingServer(t, database)
		full, userID := s.devLogin("")
		first := s.keyedCollection(full)
		second := s.secondCollection(full, userID)
		agent := s.pairWith(full, second)
		_, firstBlob := s.createBlobObject(full, first, "first ciphertext")
		_, secondBlob := s.createBlobObject(full, second, "second ciphertext")
		keys := []string{secondBlob, userID + "/\\u0000" + strings.Repeat("x", 35), uuid.NewV7().String() + "/" + uuid.NewV7().String(),
			firstBlob, secondBlob}
		response := s.expect(http.MethodPost, "/api/blobs/batch", `{"keys":["`+strings.Join(keys, `","`)+`"]}`, agent, http.StatusOK, "")
		frames := decodeFrames(t, []byte(response.Body))
		want := []blobframe.Status{blobframe.OK, blobframe.Missing, blobframe.Missing, blobframe.Missing, blobframe.OK}
		if len(frames) != len(want) {
			t.Fatalf("%d frames, want %d", len(frames), len(want))
		}
		for i, frame := range frames {
			if frame.Status != want[i] {
				t.Errorf("frame %d (%q) = %d, want %d", i, frame.Key, frame.Status, want[i])
			}
		}
	})
}
