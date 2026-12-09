package api_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel/metric/noop"

	"futo-notes-server/internal/auth"
	"futo-notes-server/internal/blobframe"
	"futo-notes-server/internal/clientip"
	"futo-notes-server/internal/hosted/config"
	"futo-notes-server/internal/hostedauth"
	storagehandlers "futo-notes-server/internal/storagesvc/handlers"
	storagemetrics "futo-notes-server/internal/storagesvc/metrics"
	"futo-notes-server/internal/storagesvc/storage"
)

const forbiddenForAccess = `{"code":"forbidden_for_access","error":"this session can't do that"}` + "\n"

func newInviteToken(t *testing.T) string {
	t.Helper()
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

type inviteBody struct {
	ID      string `json:"id"`
	Access  string `json:"access"`
	Status  string `json:"status"`
	Session *struct {
		ID   string `json:"id"`
		Kind string `json:"kind"`
	} `json:"session"`
}

type redeemBody struct {
	Token string `json:"token"`
	User  struct {
		ID string `json:"id"`
	} `json:"user"`
	CollectionID        string `json:"collection_id"`
	Access              string `json:"access"`
	SealedKey           string `json:"sealed_key"`
	StorageRefreshToken string `json:"storage_refresh_token"`
}

type sessionBody struct {
	ID         string  `json:"id"`
	Kind       string  `json:"kind"`
	Access     string  `json:"access"`
	DeviceName *string `json:"device_name"`
	IP         *string `json:"ip"`
	Current    bool    `json:"current"`
}

// keyedCollection returns the caller's vault collection, claiming it and
// setting its key material first when needed, as an app does before it
// pairs.
func (c *client) keyedCollection() string {
	c.h.t.Helper()
	claimed := c.do(http.MethodPost, "/api/collections", nil)
	if claimed.status != http.StatusOK && claimed.status != http.StatusCreated {
		c.h.t.Fatalf("claim = %d %s", claimed.status, claimed.body)
	}
	var body struct {
		Collection struct {
			ID string `json:"id"`
		} `json:"collection"`
	}
	claimed.json(c.h.t, &body)
	id := body.Collection.ID
	if c.expect(http.MethodGet, "/api/collections/"+id+"/key", nil, http.StatusOK).body == `{"key":null}`+"\n" {
		c.expect(http.MethodPut, "/api/collections/"+id+"/key", map[string]any{
			"key_salt": "salt", "key_kdf": map[string]any{"name": "argon2id"}, "encrypted_vault_key": "vault",
		}, http.StatusOK)
	}
	return id
}

// inviteRequest is a create-invite body for collection with access.
func inviteRequest(t *testing.T, collection, access string) map[string]string {
	return map[string]string{"collection_id": collection, "token": newInviteToken(t), "access": access, "sealed_key": "c2VhbGVk"}
}

// createInvite creates an invite with access as owner and returns it with
// its token.
func (c *client) createInvite(access string) (inviteBody, string) {
	c.h.t.Helper()
	body := inviteRequest(c.h.t, c.keyedCollection(), access)
	var created struct {
		Invite inviteBody `json:"invite"`
	}
	c.expect(http.MethodPost, "/api/invites", body, http.StatusCreated).json(c.h.t, &created)
	return created.Invite, body["token"]
}

// pairAgent pairs an agent with owner's vault at access and returns the
// agent, holding its bearer token, and the redeem response.
func (h *harness) pairAgent(owner *client, access string) (*client, redeemBody) {
	h.t.Helper()
	_, token := owner.createInvite(access)
	var redeemed redeemBody
	h.client().expect(http.MethodPost, "/api/invites/redeem",
		map[string]string{"token": token, "device_name": access + " agent"}, http.StatusOK).json(h.t, &redeemed)
	agent := h.client()
	agent.bearer = redeemed.Token
	return agent, redeemed
}

// rawClient is a client whose responses are not checked against the spec,
// for the 403 an agent gets on routes that do not document it.
func (h *harness) rawClient(bearer string) *client {
	jar, err := cookiejar.New(nil)
	if err != nil {
		h.t.Fatal(err)
	}
	return &client{h: h, bearer: bearer, http: &http.Client{
		Jar:           jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       time.Minute,
	}}
}

func (h *harness) sessions(c *client) []sessionBody {
	h.t.Helper()
	var listed struct {
		Sessions []sessionBody `json:"sessions"`
	}
	c.expect(http.MethodGet, "/api/sessions", nil, http.StatusOK).json(h.t, &listed)
	return listed.Sessions
}

// storageScope exchanges refresh for a storage access token and reports
// whether it may write, returning the next refresh token.
func (h *harness) storageScope(refresh string) (write bool, next string) {
	h.t.Helper()
	var issued struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	h.client().expect(http.MethodPost, "/api/storage/token", map[string]string{"refresh_token": refresh}, http.StatusOK).json(h.t, &issued)
	verifier, err := hostedauth.NewVerifier(h.apiKeys, "us-east")
	if err != nil {
		h.t.Fatal(err)
	}
	access, err := verifier.VerifyAccess(issued.AccessToken)
	if err != nil {
		h.t.Fatal(err)
	}
	return access.Write, issued.RefreshToken
}

func TestAgentPairingOnHosted(t *testing.T) {
	h := newHarness(t)
	owner, ownerTokens := h.appLogin(h.newSub())
	owner.expect(http.MethodPut, "/api/account/region", map[string]string{"region_id": "us-east"}, http.StatusOK)

	h.client().expect(http.MethodGet, "/pair/"+newInviteToken(t), nil, http.StatusOK)

	// Invites.
	// Not before the vault has key material, which the agent needs.
	var claimed struct {
		Collection struct {
			ID string `json:"id"`
		} `json:"collection"`
	}
	owner.expect(http.MethodPost, "/api/collections", nil, http.StatusCreated).json(t, &claimed)
	if res := owner.do(http.MethodPost, "/api/invites", inviteRequest(t, claimed.Collection.ID, "read")); res.status != http.StatusConflict ||
		res.body != `{"code":"vault_key_missing","error":"the collection has no vault key yet"}`+"\n" {
		t.Fatalf("invite to a keyless vault = %d %s", res.status, res.body)
	}
	owner.expect(http.MethodPost, "/api/invites", map[string]string{"token": newInviteToken(t), "access": "read", "sealed_key": "k"}, http.StatusBadRequest)
	short := inviteRequest(t, owner.keyedCollection(), "read")
	short["token"] = "short"
	owner.expect(http.MethodPost, "/api/invites", short, http.StatusBadRequest)
	invite, token := owner.createInvite("write")
	var pending struct {
		Invites []inviteBody `json:"invites"`
	}
	owner.expect(http.MethodGet, "/api/invites", nil, http.StatusOK).json(t, &pending)
	if len(pending.Invites) != 1 || pending.Invites[0].ID != invite.ID || pending.Invites[0].Status != "pending" {
		t.Fatalf("pending invites = %#v", pending.Invites)
	}

	// Redeem.
	anonymous := h.client()
	anonymous.expect(http.MethodPost, "/api/invites/redeem", map[string]string{"token": token, "device_name": " "}, http.StatusBadRequest)
	if res := anonymous.do(http.MethodPost, "/api/invites/redeem", map[string]string{"token": newInviteToken(t), "device_name": "Claude"}); res.status != http.StatusNotFound ||
		res.body != `{"code":"invite_invalid","error":"invite is not valid"}`+"\n" {
		t.Fatalf("unknown token = %d %s", res.status, res.body)
	}
	var redeemed redeemBody
	anonymous.expect(http.MethodPost, "/api/invites/redeem", map[string]string{"token": token, "device_name": "Claude"}, http.StatusOK).json(t, &redeemed)
	if redeemed.Token == "" || redeemed.User.ID != ownerTokens.User.ID || redeemed.Access != "write" ||
		redeemed.SealedKey != "c2VhbGVk" || redeemed.StorageRefreshToken == "" || redeemed.CollectionID == "" {
		t.Fatalf("redeemed = %#v", redeemed)
	}
	anonymous.expect(http.MethodPost, "/api/invites/redeem", map[string]string{"token": token, "device_name": "Again"}, http.StatusNotFound)
	var used struct {
		Invite inviteBody `json:"invite"`
	}
	owner.expect(http.MethodGet, "/api/invites/"+invite.ID, nil, http.StatusOK).json(t, &used)
	if used.Invite.Status != "used" || used.Invite.Session == nil || used.Invite.Session.Kind != "agent" {
		t.Fatalf("used invite = %#v", used.Invite)
	}

	// The agent syncs: it reads the vault, claims an upload, and gets a
	// storage token that may write.
	writer := h.client()
	writer.bearer = redeemed.Token
	writer.expect(http.MethodGet, "/api/collections/"+redeemed.CollectionID, nil, http.StatusOK)
	receipt, _ := h.receipt("us-east", ownerTokens.User.ID, 3)
	writer.expect(http.MethodPost, "/api/collections/"+redeemed.CollectionID+"/objects", map[string]string{"receipt": receipt}, http.StatusCreated)
	if write, _ := h.storageScope(redeemed.StorageRefreshToken); !write {
		t.Fatal("a write agent's storage token is read-only")
	}

	// A read agent reads, and its storage token is read-only.
	reader, readRedeemed := h.pairAgent(owner, "read")
	reader.expect(http.MethodGet, "/api/collections/"+readRedeemed.CollectionID+"/objects", nil, http.StatusOK)
	another, _ := h.receipt("us-east", ownerTokens.User.ID, 4)
	raw := h.rawClient(readRedeemed.Token)
	if res := raw.do(http.MethodPost, "/api/collections/"+readRedeemed.CollectionID+"/objects", map[string]string{"receipt": another}); res.status != http.StatusForbidden || res.body != forbiddenForAccess {
		t.Fatalf("read agent's create = %d %s", res.status, res.body)
	}
	write, next := h.storageScope(readRedeemed.StorageRefreshToken)
	if write {
		t.Fatal("a read agent's storage token may write")
	}
	if write, _ := h.storageScope(next); write {
		t.Fatal("a read agent's rotated storage token may write")
	}

	// The owner sees both agents beside its devices.
	sessions := h.sessions(owner)
	var agents []sessionBody
	for _, s := range sessions {
		if s.Kind == "agent" {
			agents = append(agents, s)
		} else if s.Access != "full" {
			t.Fatalf("device session %#v", s)
		}
	}
	if len(agents) != 2 || !slices.ContainsFunc(agents, func(s sessionBody) bool {
		return s.Access == "write" && s.DeviceName != nil && *s.DeviceName == "Claude" && s.IP != nil && *s.IP == "127.0.0.1" && !s.Current
	}) {
		t.Fatalf("agents = %#v", agents)
	}
	var writerID string
	for _, s := range agents {
		if s.Access == "write" {
			writerID = s.ID
		}
	}

	// Removing the agent signs it out and spends its storage refresh token.
	owner.expect(http.MethodDelete, "/api/sessions/"+writerID, nil, http.StatusNoContent)
	writer.expect(http.MethodGet, "/api/collections", nil, http.StatusUnauthorized)
	expectHostedError(t, h.client().do(http.MethodPost, "/api/storage/token",
		map[string]string{"refresh_token": redeemed.StorageRefreshToken}), http.StatusUnauthorized, "refresh_token_invalid")

	// Cancel, and the pending-invite cap.
	cancelled, _ := owner.createInvite("read")
	owner.expect(http.MethodDelete, "/api/invites/"+cancelled.ID, nil, http.StatusNoContent)
	for range 10 {
		owner.createInvite("read")
	}
	if res := owner.do(http.MethodPost, "/api/invites", inviteRequest(t, redeemed.CollectionID, "read")); res.status != http.StatusConflict ||
		res.body != `{"code":"too_many_invites","error":"too many pending invites"}`+"\n" {
		t.Fatalf("11th invite = %d %s", res.status, res.body)
	}
}

// TestAgentsReachOnlyWhatSyncNeeds sends every authenticated route the API
// serves as a write agent: the routes in the access table answer as they
// would anyone, every other one 403 forbidden_for_access, so a route added
// later is refused to agents until it is listed.
func TestAgentsReachOnlyWhatSyncNeeds(t *testing.T) {
	h := newHarness(t)
	owner, _ := h.appLogin(h.newSub())
	owner.expect(http.MethodPut, "/api/account/region", map[string]string{"region_id": "us-east"}, http.StatusOK)
	_, redeemed := h.pairAgent(owner, "write")
	agent := h.rawClient(redeemed.Token)

	public := []string{
		"GET /api/regions", "GET /api/auth/oidc/start", "GET /api/auth/oidc/callback", "POST /api/auth/oidc/token",
		"POST /api/storage/token", "POST /api/invites/redeem", "POST /api/billing/webhooks/{provider}",
	}
	agentRoutes := []string{
		"GET /api/auth", "GET /api/collections", "POST /api/collections", "GET /api/collections/{id}",
		"GET /api/collections/{id}/key", "GET /api/collections/{id}/objects", "POST /api/collections/{id}/objects",
		"POST /api/collections/{id}/objects/batch", "GET /api/collections/{id}/objects/{objectId}",
		"PUT /api/collections/{id}/objects/{objectId}", "DELETE /api/collections/{id}/objects/{objectId}",
		"GET /api/collections/{id}/create-mutations/{mutationId}", "POST /api/collections/{id}/blobs/grant",
		"GET /api/sync/events",
	}
	fill := strings.NewReplacer("{id}", redeemed.CollectionID, "{objectId}", absentID, "{mutationId}", "absent-mutation",
		"{provider}", "web")
	checked := 0
	for _, route := range h.server.Routes() {
		method, pattern, _ := strings.Cut(route, " ")
		if !strings.HasPrefix(pattern, "/api/") || slices.Contains(public, route) || route == "POST /api/auth/logout" {
			continue
		}
		checked++
		path := fill.Replace(pattern)
		if pattern == "/api/sync/events" {
			// The stream stays open; its access is checked before it starts.
			continue
		}
		res := agent.do(method, path, map[string]any{})
		denied := res.status == http.StatusForbidden && strings.Contains(res.body, `"code":"forbidden_for_access"`)
		if slices.Contains(agentRoutes, route) {
			if denied {
				t.Errorf("%s = 403 forbidden_for_access, want it allowed", route)
			}
		} else if !denied {
			t.Errorf("%s = %d %s, want 403 forbidden_for_access", route, res.status, res.body)
		}
	}
	if checked < 30 {
		t.Fatalf("checked only %d routes", checked)
	}

	// The account routes refuse in the hosted shape.
	expectHostedError(t, agent.do(http.MethodGet, "/api/account", nil), http.StatusForbidden, "forbidden_for_access")
	// The dashboard does not open with an agent's token as its cookie.
	browser := h.rawClient("")
	res := browser.do(http.MethodGet, "/dashboard", nil, "Cookie", "session="+redeemed.Token)
	expectRenderedError(t, res, http.StatusForbidden)
	// What the agent is denied on the pairing surface is documented.
	documented := h.client()
	documented.bearer = redeemed.Token
	invite, _ := owner.createInvite("read")
	for _, req := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/api/invites", inviteRequest(t, redeemed.CollectionID, "read")},
		{http.MethodGet, "/api/invites", nil},
		{http.MethodGet, "/api/invites/" + invite.ID, nil},
		{http.MethodDelete, "/api/invites/" + invite.ID, nil},
		{http.MethodGet, "/api/sessions", nil},
		{http.MethodDelete, "/api/sessions/" + absentID, nil},
	} {
		if res := documented.do(req.method, req.path, req.body); res.status != http.StatusForbidden || res.body != forbiddenForAccess {
			t.Errorf("%s %s = %d %s, want 403", req.method, req.path, res.status, res.body)
		}
	}
	// Logout is the agent's to use.
	documented.expect(http.MethodPost, "/api/auth/logout", nil, http.StatusNoContent)
}

// TestInvitesAndSessionsStayInTheirAccount pairs an agent with one account
// and shows another account cannot see or touch the invite or the session.
func TestInvitesAndSessionsStayInTheirAccount(t *testing.T) {
	h := newHarness(t)
	owner, ownerTokens := h.appLogin(h.newSub())
	stranger, strangerTokens := h.appLogin(h.newSub())
	invite, _ := owner.createInvite("write")
	_, redeemed := h.pairAgent(owner, "read")
	if redeemed.User.ID != ownerTokens.User.ID {
		t.Fatalf("redeemed for %s, want the inviting account %s", redeemed.User.ID, ownerTokens.User.ID)
	}
	var agentID string
	for _, s := range h.sessions(owner) {
		if s.Kind == "agent" {
			agentID = s.ID
		}
	}

	notFound := func(res response) {
		t.Helper()
		if res.status != http.StatusNotFound || res.body != `{"error":"not found"}`+"\n" {
			t.Fatalf("response = %d %s, want 404", res.status, res.body)
		}
	}
	notFound(stranger.do(http.MethodPost, "/api/invites", inviteRequest(t, redeemed.CollectionID, "write")))
	notFound(stranger.do(http.MethodPost, "/api/invites", inviteRequest(t, absentID, "write")))
	notFound(stranger.do(http.MethodGet, "/api/invites/"+invite.ID, nil))
	notFound(stranger.do(http.MethodDelete, "/api/invites/"+invite.ID, nil))
	notFound(stranger.do(http.MethodDelete, "/api/sessions/"+agentID, nil))
	var theirs struct {
		Invites []inviteBody `json:"invites"`
	}
	stranger.expect(http.MethodGet, "/api/invites", nil, http.StatusOK).json(t, &theirs)
	if len(theirs.Invites) != 0 {
		t.Fatalf("stranger's invites = %#v", theirs.Invites)
	}
	for _, s := range h.sessions(stranger) {
		if s.ID == agentID || s.Kind == "agent" {
			t.Fatalf("stranger sees %#v", s)
		}
	}
	// The stranger's own collection is not the agent's.
	var collections struct {
		Collections []struct {
			ID string `json:"id"`
		} `json:"collections"`
	}
	stranger.expect(http.MethodPost, "/api/collections", nil, http.StatusCreated)
	stranger.expect(http.MethodGet, "/api/collections", nil, http.StatusOK).json(t, &collections)
	if len(collections.Collections) != 1 || collections.Collections[0].ID == redeemed.CollectionID {
		t.Fatalf("stranger %s collections = %#v", strangerTokens.User.ID, collections)
	}

	// The owner's invite is untouched.
	var got struct {
		Invite inviteBody `json:"invite"`
	}
	owner.expect(http.MethodGet, "/api/invites/"+invite.ID, nil, http.StatusOK).json(t, &got)
	if got.Invite.Status != "pending" {
		t.Fatalf("invite = %#v", got.Invite)
	}
}

// TestRedeemRateLimitBehindTrustedProxy runs the API behind a trusted proxy
// (the test client, on loopback): redeems are limited per forwarded client,
// and the agent session records the forwarded address.
func TestRedeemRateLimitBehindTrustedProxy(t *testing.T) {
	proxies, err := clientip.ParseProxies("127.0.0.1, ::1")
	if err != nil {
		t.Fatal(err)
	}
	h := newHarnessWith(t, func(c *config.Config) { c.TrustedProxies = proxies })
	owner, _ := h.appLogin(h.newSub())
	anonymous := h.client()
	redeem := func(token, forwardedFor string) response {
		t.Helper()
		return anonymous.do(http.MethodPost, "/api/invites/redeem",
			map[string]string{"token": token, "device_name": "Proxied"}, "X-Forwarded-For", forwardedFor)
	}
	for attempt := 1; attempt <= 10; attempt++ {
		if res := redeem(newInviteToken(t), "198.51.100.1, 203.0.113.7"); res.status != http.StatusNotFound {
			t.Fatalf("attempt %d = %d %s", attempt, res.status, res.body)
		}
	}
	res := redeem(newInviteToken(t), "203.0.113.7")
	if res.status != http.StatusTooManyRequests || res.header.Get("Retry-After") == "" {
		t.Fatalf("11th attempt = %d %v %s", res.status, res.header, res.body)
	}
	_, token := owner.createInvite("read")
	if res := redeem(token, "203.0.113.8"); res.status != http.StatusOK {
		t.Fatalf("another client's redeem = %d %s", res.status, res.body)
	}
	if !slices.ContainsFunc(h.sessions(owner), func(s sessionBody) bool {
		return s.Kind == "agent" && s.IP != nil && *s.IP == "203.0.113.8"
	}) {
		t.Fatal("the agent session does not record the forwarded address")
	}
}

// TestPairingLinkTokenStaysOutOfLogs fetches a pairing link, and spellings of
// it that do not route, and finds the token in no log line.
func TestPairingLinkTokenStaysOutOfLogs(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Logger
	log.Logger = zerolog.New(&logs)
	t.Cleanup(func() { log.Logger = previous })
	h := newHarness(t)
	token := newInviteToken(t)
	c := h.rawClient("")
	if res := c.do(http.MethodGet, "/pair/"+token, nil); res.status != http.StatusOK {
		t.Fatalf("pair page = %d", res.status)
	}
	c.do(http.MethodGet, "/PAIR/"+token, nil)
	c.do(http.MethodPost, "/pair/"+token, nil)
	if strings.Contains(logs.String(), token) || !strings.Contains(logs.String(), "/pair/[redacted]") {
		t.Fatalf("logs:\n%s", logs.String())
	}
}

// TestAgentCredentialsAreUnknownToOlderReplicas looks an agent's session token
// and storage refresh tokens up the way a replica from before agent sessions
// does, by their plain SHA-256: none is found, so during a rolling deploy or
// after a rollback such a replica answers 401 instead of granting full
// access or a writable storage token. Its session never counts as a recent
// sign-in either.
func TestAgentCredentialsAreUnknownToOlderReplicas(t *testing.T) {
	h := newHarness(t)
	owner, ownerTokens := h.appLogin(h.newSub())
	owner.expect(http.MethodPut, "/api/account/region", map[string]string{"region_id": "us-east"}, http.StatusOK)
	_, redeemed := h.pairAgent(owner, "read")
	_, next := h.storageScope(redeemed.StorageRefreshToken)
	plain := func(token string) []byte {
		sum := sha256.Sum256([]byte(token))
		return sum[:]
	}
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := h.database.QueryRowContext(t.Context(), query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, token := range []string{redeemed.Token, redeemed.StorageRefreshToken, next} {
		if !strings.HasPrefix(token, auth.AgentTokenPrefix) {
			t.Fatalf("agent credential %q lacks the agent prefix", token)
		}
		if n := count(`SELECT count(*) FROM sessions WHERE access_token_hash = $1`, plain(token)) +
			count(`SELECT count(*) FROM storage_refresh_tokens WHERE token_hash = $1`, plain(token)); n != 0 {
			t.Fatalf("a plain-hash lookup of %q found %d rows", token, n)
		}
	}
	// An old replica's lookup is the SHA-256 of any string a client sends,
	// so not even the agent's token under another prefix may be stored as a
	// SHA-256-sized hash.
	if n := count(`SELECT count(*) FROM sessions WHERE user_id = $1 AND kind = 'agent' AND length(access_token_hash) = 32`,
		ownerTokens.User.ID) + count(`SELECT count(*) FROM storage_refresh_tokens t JOIN sessions s ON s.id = t.session_id
		WHERE s.user_id = $1 AND s.kind = 'agent' AND length(t.token_hash) = 32`, ownerTokens.User.ID); n != 0 {
		t.Fatalf("%d agent credentials are stored as a 32-byte hash an old replica can look up", n)
	}
	if n := count(`SELECT count(*) FROM sessions WHERE access_token_hash = $1`, plain(ownerTokens.Token)); n != 1 {
		t.Fatalf("a plain-hash lookup of the owner's token found %d rows", n)
	}
	if n := count(`SELECT count(*) FROM sessions WHERE user_id = $1 AND kind = 'agent' AND authenticated_at = to_timestamp(0)`,
		ownerTokens.User.ID); n != 1 {
		t.Fatalf("%d agent sessions signed in at the epoch, want 1", n)
	}
}

// TestAgentIsScopedToItsCollection pairs a write agent with the second of an
// account's two collections: it sees and syncs that collection only, and its
// session, storage refresh token included, ends when the collection is
// deleted.
func TestAgentIsScopedToItsCollection(t *testing.T) {
	h := newHarness(t)
	owner, ownerTokens := h.appLogin(h.newSub())
	owner.expect(http.MethodPut, "/api/account/region", map[string]string{"region_id": "us-east"}, http.StatusOK)
	first := owner.keyedCollection()
	second := uuid.NewV7().String()
	if _, err := h.database.ExecContext(t.Context(), `INSERT INTO collections (id, user_id, created_at) VALUES ($1, $2, $3)`,
		second, ownerTokens.User.ID, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	owner.expect(http.MethodPut, "/api/collections/"+second+"/key", map[string]any{
		"key_salt": "salt", "key_kdf": map[string]any{"name": "argon2id"}, "encrypted_vault_key": "vault",
	}, http.StatusOK)
	firstReceipt, _ := h.receipt("us-east", ownerTokens.User.ID, 3)
	var firstObject struct {
		Object struct {
			ID string `json:"id"`
		} `json:"object"`
	}
	owner.expect(http.MethodPost, "/api/collections/"+first+"/objects", map[string]string{"receipt": firstReceipt},
		http.StatusCreated).json(t, &firstObject)

	invite := inviteRequest(t, second, "write")
	owner.expect(http.MethodPost, "/api/invites", invite, http.StatusCreated)
	var redeemed redeemBody
	h.client().expect(http.MethodPost, "/api/invites/redeem",
		map[string]string{"token": invite["token"], "device_name": "Scoped agent"}, http.StatusOK).json(t, &redeemed)
	if redeemed.CollectionID != second {
		t.Fatalf("redeemed collection %q, want %q", redeemed.CollectionID, second)
	}
	agent := h.client()
	agent.bearer = redeemed.Token

	var listed struct {
		Collections []struct {
			ID string `json:"id"`
		} `json:"collections"`
	}
	agent.expect(http.MethodGet, "/api/collections", nil, http.StatusOK).json(t, &listed)
	if len(listed.Collections) != 1 || listed.Collections[0].ID != second {
		t.Fatalf("agent lists %#v, want only %s", listed.Collections, second)
	}
	var claimed struct {
		Collection struct {
			ID string `json:"id"`
		} `json:"collection"`
	}
	agent.expect(http.MethodPost, "/api/collections", nil, http.StatusOK).json(t, &claimed)
	if claimed.Collection.ID != second {
		t.Fatalf("agent claims %s, want %s", claimed.Collection.ID, second)
	}

	raw := h.rawClient(redeemed.Token)
	agentReceipt, _ := h.receipt("us-east", ownerTokens.User.ID, 4)
	for _, req := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/collections/" + first, nil},
		{http.MethodGet, "/api/collections/" + first + "/key", nil},
		{http.MethodGet, "/api/collections/" + first + "/objects", nil},
		{http.MethodGet, "/api/collections/" + first + "/objects/" + firstObject.Object.ID, nil},
		{http.MethodPost, "/api/collections/" + first + "/objects", map[string]string{"receipt": agentReceipt}},
		{http.MethodPost, "/api/collections/" + first + "/objects/batch", map[string]any{}},
		{http.MethodPut, "/api/collections/" + first + "/objects/" + firstObject.Object.ID, map[string]any{"version": 1, "receipt": agentReceipt}},
		{http.MethodDelete, "/api/collections/" + first + "/objects/" + firstObject.Object.ID + "?version=1", nil},
	} {
		if res := raw.do(req.method, req.path, req.body); res.status != http.StatusForbidden || res.body != forbiddenForAccess {
			t.Errorf("%s %s = %d %s, want 403", req.method, req.path, res.status, res.body)
		}
	}
	agent.expect(http.MethodPost, "/api/collections/"+second+"/objects", map[string]string{"receipt": agentReceipt}, http.StatusCreated)
	owner.expect(http.MethodGet, "/api/collections/"+first+"/objects/"+firstObject.Object.ID, nil, http.StatusOK)

	owner.expect(http.MethodDelete, "/api/collections/"+second, nil, http.StatusNoContent)
	agent.expect(http.MethodGet, "/api/auth", nil, http.StatusUnauthorized)
	expectHostedError(t, h.client().do(http.MethodPost, "/api/storage/token",
		map[string]string{"refresh_token": redeemed.StorageRefreshToken}), http.StatusUnauthorized, "refresh_token_invalid")
}

// memBlobs is an in-memory storage.Storage holding the blobs a test puts.
type memBlobs map[string][]byte

func (m memBlobs) PutObject(_ context.Context, key string, body io.Reader, _ int64) error {
	data, err := io.ReadAll(body)
	m[key] = data
	return err
}

func (m memBlobs) GetObject(_ context.Context, key, _ string) (*storage.Object, error) {
	data, ok := m[key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return &storage.Object{Body: io.NopCloser(bytes.NewReader(data)), Length: int64(len(data))}, nil
}

func (memBlobs) ListObjects(context.Context, string, string, int) (storage.ListPage, error) {
	return storage.ListPage{}, errors.New("not implemented")
}

func (memBlobs) DeleteObjects(context.Context, []string) ([]storage.DeleteError, error) {
	return nil, errors.New("not implemented")
}

// storageService starts the us-east storage service, trusting the API's
// keys, over blobs.
func (h *harness) storageService(blobs memBlobs) string {
	h.t.Helper()
	verifier, err := hostedauth.NewVerifier(h.apiKeys, "us-east")
	if err != nil {
		h.t.Fatal(err)
	}
	m, err := storagemetrics.NewMetrics(noop.NewMeterProvider().Meter("test"))
	if err != nil {
		h.t.Fatal(err)
	}
	service := &storagehandlers.Server{Storage: blobs, Verifier: verifier, Signer: h.signers["us-east"], Metrics: m}
	srv := httptest.NewServer(service.Handler())
	h.t.Cleanup(srv.Close)
	return srv.URL
}

// TestAgentDownloadsOnlyItsCollectionsBlobs gives the owner's two
// collections a blob each in storage and pairs an agent with the second:
// neither the agent's storage access token nor any grant the API hands it
// downloads the first collection's blob, by single or batch download, while
// a grant for its own collection's blob does.
func TestAgentDownloadsOnlyItsCollectionsBlobs(t *testing.T) {
	h := newHarness(t)
	owner, ownerTokens := h.appLogin(h.newSub())
	owner.expect(http.MethodPut, "/api/account/region", map[string]string{"region_id": "us-east"}, http.StatusOK)
	userID := ownerTokens.User.ID
	first := owner.keyedCollection()
	second := uuid.NewV7().String()
	if _, err := h.database.ExecContext(t.Context(), `INSERT INTO collections (id, user_id, created_at) VALUES ($1, $2, $3)`,
		second, userID, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	owner.expect(http.MethodPut, "/api/collections/"+second+"/key", map[string]any{
		"key_salt": "salt", "key_kdf": map[string]any{"name": "argon2id"}, "encrypted_vault_key": "vault",
	}, http.StatusOK)
	blobs := memBlobs{}
	put := func(collection string) string {
		receipt, key := h.receipt("us-east", userID, 3)
		owner.expect(http.MethodPost, "/api/collections/"+collection+"/objects", map[string]string{"receipt": receipt}, http.StatusCreated)
		blobs[key] = []byte(collection[:3])
		return key
	}
	firstKey, secondKey := put(first), put(second)
	storageURL := h.storageService(blobs)

	invite := inviteRequest(t, second, "write")
	owner.expect(http.MethodPost, "/api/invites", invite, http.StatusCreated)
	var redeemed redeemBody
	h.client().expect(http.MethodPost, "/api/invites/redeem",
		map[string]string{"token": invite["token"], "device_name": "Scoped agent"}, http.StatusOK).json(t, &redeemed)
	agent := h.client()
	agent.bearer = redeemed.Token
	var issued struct {
		AccessToken string `json:"access_token"`
	}
	h.client().expect(http.MethodPost, "/api/storage/token", map[string]string{"refresh_token": redeemed.StorageRefreshToken},
		http.StatusOK).json(t, &issued)

	get := func(token, key string) int {
		req, err := http.NewRequest(http.MethodGet, storageURL+"/blobs/"+key, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	batch := func(token string, keys ...string) []blobframe.Status {
		body, err := json.Marshal(map[string][]string{"keys": keys})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, storageURL+"/blobs/batch", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("batch = %d", res.StatusCode)
		}
		var statuses []blobframe.Status
		for {
			frame, err := blobframe.ReadFrame(res.Body)
			if errors.Is(err, io.EOF) {
				return statuses
			}
			if err != nil {
				t.Fatal(err)
			}
			statuses = append(statuses, frame.Status)
		}
	}
	missing := []blobframe.Status{blobframe.Missing, blobframe.Missing}
	if status := get(issued.AccessToken, firstKey); status != http.StatusNotFound {
		t.Errorf("the agent's storage access token downloads the other collection's blob: %d", status)
	}
	if got := batch(issued.AccessToken, firstKey, secondKey); !slices.Equal(got, missing) {
		t.Errorf("the agent's storage access token batch-downloads %v, want only missing frames", got)
	}

	var grant struct {
		AccessToken string    `json:"access_token"`
		ExpiresAt   time.Time `json:"expires_at"`
		Keys        []string  `json:"keys"`
		Region      struct {
			ID string `json:"id"`
		} `json:"region"`
	}
	agent.expect(http.MethodPost, "/api/collections/"+second+"/blobs/grant",
		map[string][]string{"keys": {firstKey, secondKey, "not a key"}}, http.StatusOK).json(t, &grant)
	if !slices.Equal(grant.Keys, []string{secondKey}) || grant.Region.ID != "us-east" || grant.ExpiresAt.Before(time.Now()) {
		t.Fatalf("grant = %+v, want only %s", grant, secondKey)
	}
	if status := get(grant.AccessToken, secondKey); status != http.StatusOK {
		t.Errorf("the grant does not download its blob: %d", status)
	}
	if status := get(grant.AccessToken, firstKey); status != http.StatusNotFound {
		t.Errorf("the grant downloads the other collection's blob: %d", status)
	}
	if got := batch(grant.AccessToken, firstKey, secondKey); !slices.Equal(got, []blobframe.Status{blobframe.Missing, blobframe.OK}) {
		t.Errorf("the grant batch-downloads %v, want missing then OK", got)
	}
	if res := h.rawClient(redeemed.Token).do(http.MethodPost, "/api/collections/"+first+"/blobs/grant",
		map[string][]string{"keys": {firstKey}}); res.status != http.StatusForbidden || res.body != forbiddenForAccess {
		t.Errorf("a grant on the other collection = %d %s, want 403", res.status, res.body)
	}

	// The owner's access token still reaches every blob of the account.
	var ownerIssued struct {
		AccessToken string `json:"access_token"`
	}
	h.client().expect(http.MethodPost, "/api/storage/token", map[string]string{"refresh_token": ownerTokens.StorageRefreshToken},
		http.StatusOK).json(t, &ownerIssued)
	if got := batch(ownerIssued.AccessToken, firstKey, secondKey); !slices.Equal(got, []blobframe.Status{blobframe.OK, blobframe.OK}) {
		t.Errorf("the owner batch-downloads %v", got)
	}

	grantPath := "/api/collections/" + second + "/blobs/grant"
	agent.expect(http.MethodPost, grantPath, map[string][]string{"keys": {}}, http.StatusBadRequest)
	agent.expect(http.MethodPost, grantPath, map[string]string{"keys": strings.Repeat("x", 65<<10)}, http.StatusRequestEntityTooLarge)
	regionless, _ := h.appLogin(h.newSub())
	regionless.expect(http.MethodPost, "/api/collections/"+absentID+"/blobs/grant", map[string][]string{"keys": {firstKey}}, http.StatusConflict)
}
