package mockoidc_test

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"futo-notes-server/internal/mockoidc"
	"futo-notes-server/internal/mockoidc/mockoidctest"
)

const (
	testClientID     = "notes-test-client"
	testClientSecret = "notes test secret"
	testRedirect     = "http://app.test/api/auth/oidc/callback"
)

func testConfig() mockoidc.Config {
	return mockoidc.Config{
		ClientID:     testClientID,
		ClientSecret: testClientSecret,
		RedirectURIs: []string{testRedirect},
	}
}

type relyingParty struct {
	provider *oidc.Provider
	oauth    oauth2.Config
	verifier *oidc.IDTokenVerifier
}

func newRelyingParty(t *testing.T, issuer string) relyingParty {
	t.Helper()
	provider, err := oidc.NewProvider(context.Background(), issuer)
	if err != nil {
		t.Fatalf("discovery: %v", err)
	}
	return relyingParty{
		provider: provider,
		oauth: oauth2.Config{
			ClientID:     testClientID,
			ClientSecret: testClientSecret,
			Endpoint:     provider.Endpoint(),
			RedirectURL:  testRedirect,
			Scopes:       []string{oidc.ScopeOpenID, "profile", "email"},
		},
		verifier: provider.Verifier(&oidc.Config{ClientID: testClientID}),
	}
}

var noRedirects = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// callbackQuery returns the query of the issuer's redirect, failing unless it
// redirected to testRedirect.
func callbackQuery(t *testing.T, resp *http.Response) url.Values {
	t.Helper()
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d, want 302: %s", resp.StatusCode, body)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("location: %v", err)
	}
	if got := loc.Scheme + "://" + loc.Host + loc.Path; got != testRedirect {
		t.Fatalf("redirected to %q, want %q", got, testRedirect)
	}
	return loc.Query()
}

func TestCodeFlowWithLoginForm(t *testing.T) {
	srv := mockoidctest.Start(t, testConfig())
	rp := newRelyingParty(t, srv.URL)
	ctx := context.Background()

	pkce := oauth2.GenerateVerifier()
	authURL := rp.oauth.AuthCodeURL("state-123", oauth2.S256ChallengeOption(pkce), oidc.Nonce("nonce-456"))

	page, err := http.Get(authURL)
	if err != nil {
		t.Fatalf("authorize: %v", err)
	}
	body, _ := io.ReadAll(page.Body)
	page.Body.Close()
	if page.StatusCode != http.StatusOK || !strings.Contains(string(body), `<form method="post"`) {
		t.Fatalf("login form: status %d\n%s", page.StatusCode, body)
	}

	form := url.Values{"sub": {"user-1"}, "email": {"alice@example.test"}, "name": {"Alice"}}
	for _, m := range regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]*)">`).FindAllStringSubmatch(string(body), -1) {
		form.Add(m[1], html.UnescapeString(m[2]))
	}
	resp, err := noRedirects.PostForm(srv.URL+"/authorize", form)
	if err != nil {
		t.Fatalf("submit login: %v", err)
	}
	q := callbackQuery(t, resp)
	if q.Get("state") != "state-123" || q.Get("iss") != srv.URL {
		t.Fatalf("callback query %v", q)
	}

	tok, err := rp.oauth.Exchange(ctx, q.Get("code"), oauth2.VerifierOption(pkce))
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	rawID, _ := tok.Extra("id_token").(string)
	idToken, err := rp.verifier.Verify(ctx, rawID)
	if err != nil {
		t.Fatalf("verify id token: %v", err)
	}
	if idToken.Subject != "user-1" || idToken.Nonce != "nonce-456" {
		t.Errorf("id token sub %q nonce %q", idToken.Subject, idToken.Nonce)
	}
	var claims struct {
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
		Name          string `json:"name"`
	}
	if err := idToken.Claims(&claims); err != nil {
		t.Fatalf("claims: %v", err)
	}
	if claims.Email != "alice@example.test" || !claims.EmailVerified || claims.Name != "Alice" {
		t.Errorf("id token claims %+v", claims)
	}

	info, err := rp.provider.UserInfo(ctx, oauth2.StaticTokenSource(tok))
	if err != nil {
		t.Fatalf("userinfo: %v", err)
	}
	if info.Subject != "user-1" || info.Email != "alice@example.test" || !info.EmailVerified {
		t.Errorf("userinfo %+v", info)
	}

	if _, err := rp.oauth.Exchange(ctx, q.Get("code"), oauth2.VerifierOption(pkce)); err == nil {
		t.Error("code was accepted twice")
	}
}

func testAuthorize(t *testing.T, srv *httptest.Server, rp relyingParty, sub, pkce string) url.Values {
	t.Helper()
	u, _ := url.Parse(rp.oauth.AuthCodeURL("s", oauth2.S256ChallengeOption(pkce)))
	q := u.Query()
	q.Set("sub", sub)
	resp, err := noRedirects.Get(srv.URL + "/test/authorize?" + q.Encode())
	if err != nil {
		t.Fatalf("test authorize: %v", err)
	}
	return callbackQuery(t, resp)
}

func TestTestAuthorizeShortcut(t *testing.T) {
	srv := mockoidctest.Start(t, testConfig())
	rp := newRelyingParty(t, srv.URL)
	ctx := context.Background()
	pkce := oauth2.GenerateVerifier()

	code := testAuthorize(t, srv, rp, "283749283749", pkce).Get("code")
	tok, err := rp.oauth.Exchange(ctx, code, oauth2.VerifierOption(pkce))
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	idToken, err := rp.verifier.Verify(ctx, tok.Extra("id_token").(string))
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	var claims struct {
		Email string `json:"email"`
		Name  string `json:"name"`
	}
	if err := idToken.Claims(&claims); err != nil {
		t.Fatalf("claims: %v", err)
	}
	if idToken.Subject != "283749283749" || claims.Email != "283749283749@example.test" || claims.Name != "283749283749" {
		t.Errorf("sub %q claims %+v", idToken.Subject, claims)
	}
}

// testClaims runs /test/authorize for sub with extra parameters and decodes
// the claims of the ID token it leads to into claims.
func testClaims(t *testing.T, srv *httptest.Server, rp relyingParty, sub string, extra url.Values, claims any) {
	t.Helper()
	pkce := oauth2.GenerateVerifier()
	u, _ := url.Parse(rp.oauth.AuthCodeURL("s", oauth2.S256ChallengeOption(pkce)))
	q := u.Query()
	q.Set("sub", sub)
	maps.Copy(q, extra)
	resp, err := noRedirects.Get(srv.URL + "/test/authorize?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	code := callbackQuery(t, resp).Get("code")
	tok, err := rp.oauth.Exchange(context.Background(), code, oauth2.VerifierOption(pkce))
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	idToken, err := rp.verifier.Verify(context.Background(), tok.Extra("id_token").(string))
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if err := idToken.Claims(claims); err != nil {
		t.Fatal(err)
	}
}

// authTimeOf runs /test/authorize for sub with extra parameters and returns
// the auth_time of the ID token it leads to.
func authTimeOf(t *testing.T, srv *httptest.Server, rp relyingParty, sub string, extra url.Values) int64 {
	t.Helper()
	var claims struct {
		AuthTime int64 `json:"auth_time"`
	}
	testClaims(t, srv, rp, sub, extra, &claims)
	if claims.AuthTime == 0 {
		t.Fatal("no auth_time claim")
	}
	return claims.AuthTime
}

func TestEmailVerifiedOverride(t *testing.T) {
	srv := mockoidctest.Start(t, testConfig())
	rp := newRelyingParty(t, srv.URL)
	for value, want := range map[string]bool{"": true, "true": true, "false": false} {
		var claims struct {
			EmailVerified *bool `json:"email_verified"`
		}
		testClaims(t, srv, rp, "user-1", url.Values{"email_verified": {value}}, &claims)
		if claims.EmailVerified == nil || *claims.EmailVerified != want {
			t.Errorf("email_verified=%q: claim = %v, want %v", value, claims.EmailVerified, want)
		}
	}

	u, _ := url.Parse(rp.oauth.AuthCodeURL("s", oauth2.S256ChallengeOption(oauth2.GenerateVerifier())))
	q := u.Query()
	q.Set("sub", "user-1")
	q.Set("email_verified", "maybe")
	resp, err := noRedirects.Get(srv.URL + "/test/authorize?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("email_verified=maybe: status %d, want 400", resp.StatusCode)
	}

	// The form offers it as a checkbox, and never passes a query's value
	// through as a hidden field ahead of it.
	q.Set("email_verified", "false")
	page, err := http.Get(srv.URL + "/authorize?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(page.Body)
	page.Body.Close()
	if !strings.Contains(string(body), `<input name="email_verified" type="checkbox" value="false"`) ||
		strings.Contains(string(body), `type="hidden" name="email_verified"`) {
		t.Errorf("login form:\n%s", body)
	}
}

func TestTestAuthorizeSignsInAfresh(t *testing.T) {
	srv := mockoidctest.Start(t, testConfig())
	rp := newRelyingParty(t, srv.URL)

	// Playing a provider that answers with an old SSO session: the token
	// carries the forced auth_time.
	stale := time.Now().Add(-time.Hour).Unix()
	if got := authTimeOf(t, srv, rp, "user-1", url.Values{"auth_time": {strconv.FormatInt(stale, 10)}}); got != stale {
		t.Fatalf("forced auth_time = %d, want %d", got, stale)
	}
	// Otherwise every sign-in is recorded as now, even for a subject that
	// signed in before and with no max_age or prompt. auth_time has whole seconds, so
	// wait one out between sign-ins.
	first := authTimeOf(t, srv, rp, "user-2", nil)
	for _, extra := range []url.Values{nil, {"max_age": {"3600"}}, {"max_age": {"0"}}, {"prompt": {"login"}},
		{"prompt": {"login"}, "max_age": {"0"}}} {
		time.Sleep(1100 * time.Millisecond)
		before := time.Now().Unix()
		if got := authTimeOf(t, srv, rp, "user-2", extra); got < before || got <= first {
			t.Fatalf("auth_time with %v = %d, want now (>= %d, after the first sign-in's %d)", extra, got, before, first)
		}
	}
}

func TestTokenEndpointRejects(t *testing.T) {
	srv := mockoidctest.Start(t, testConfig())
	rp := newRelyingParty(t, srv.URL)
	ctx := context.Background()

	cases := map[string]func(code, pkce string) error{
		"wrong code_verifier": func(code, _ string) error {
			_, err := rp.oauth.Exchange(ctx, code, oauth2.VerifierOption(oauth2.GenerateVerifier()))
			return err
		},
		"missing code_verifier": func(code, _ string) error {
			_, err := rp.oauth.Exchange(ctx, code)
			return err
		},
		"wrong client secret": func(code, pkce string) error {
			c := rp.oauth
			c.ClientSecret = "nope"
			_, err := c.Exchange(ctx, code, oauth2.VerifierOption(pkce))
			return err
		},
		"client secret in body": func(code, pkce string) error {
			c := rp.oauth
			c.Endpoint.AuthStyle = oauth2.AuthStyleInParams
			_, err := c.Exchange(ctx, code, oauth2.VerifierOption(pkce))
			return err
		},
		"different redirect_uri": func(code, pkce string) error {
			c := rp.oauth
			c.RedirectURL = "http://app.test/other"
			_, err := c.Exchange(ctx, code, oauth2.VerifierOption(pkce))
			return err
		},
		"unknown code": func(_, pkce string) error {
			_, err := rp.oauth.Exchange(ctx, "made-up", oauth2.VerifierOption(pkce))
			return err
		},
	}
	for name, exchange := range cases {
		t.Run(name, func(t *testing.T) {
			pkce := oauth2.GenerateVerifier()
			code := testAuthorize(t, srv, rp, "user-1", pkce).Get("code")
			err := exchange(code, pkce)
			if _, ok := errors.AsType[*oauth2.RetrieveError](err); !ok {
				t.Fatalf("got %v, want an OAuth error", err)
			}
			// Once the client is authenticated, a failed exchange of this code
			// still burns it, as single use requires.
			wantRedeemable := strings.Contains(name, "secret") || name == "unknown code"
			if _, err := rp.oauth.Exchange(ctx, code, oauth2.VerifierOption(pkce)); (err == nil) != wantRedeemable {
				t.Errorf("code redeemable afterwards: %v, want %v", err == nil, wantRedeemable)
			}
		})
	}
}

func TestAuthorizeRejects(t *testing.T) {
	srv := mockoidctest.Start(t, testConfig())
	rp := newRelyingParty(t, srv.URL)
	base, _ := url.Parse(rp.oauth.AuthCodeURL("s", oauth2.S256ChallengeOption(oauth2.GenerateVerifier())))

	cases := map[string]func(url.Values){
		"no PKCE":               func(q url.Values) { q.Del("code_challenge"); q.Del("code_challenge_method") },
		"plain PKCE":            func(q url.Values) { q.Set("code_challenge_method", "plain") },
		"bad challenge":         func(q url.Values) { q.Set("code_challenge", "short") },
		"unknown client":        func(q url.Values) { q.Set("client_id", "other") },
		"unregistered redirect": func(q url.Values) { q.Set("redirect_uri", "http://evil.test/cb") },
		"no openid scope":       func(q url.Values) { q.Set("scope", "email") },
		"implicit flow":         func(q url.Values) { q.Set("response_type", "token") },
		"negative max_age":      func(q url.Values) { q.Set("max_age", "-1") },
		"non-numeric max_age":   func(q url.Values) { q.Set("max_age", "soon") },
		"unsupported prompt":    func(q url.Values) { q.Set("prompt", "consent") },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			q := base.Query()
			mutate(q)
			for _, path := range []string{"/authorize", "/test/authorize"} {
				q.Set("sub", "user-1")
				resp, err := noRedirects.Get(srv.URL + path + "?" + q.Encode())
				if err != nil {
					t.Fatalf("%s: %v", path, err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusBadRequest {
					t.Errorf("%s: status %d, want 400", path, resp.StatusCode)
				}
			}
		})
	}
}

func TestUserinfoRejectsUnknownToken(t *testing.T) {
	srv := mockoidctest.Start(t, testConfig())
	rp := newRelyingParty(t, srv.URL)
	_, err := rp.provider.UserInfo(context.Background(), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "nope", TokenType: "Bearer"}))
	if err == nil {
		t.Fatal("userinfo accepted an unknown token")
	}
}

// TestNoEndSession checks the issuer, like Clerk, offers no RP-initiated
// logout.
func TestNoEndSession(t *testing.T) {
	srv := mockoidctest.Start(t, testConfig())
	var discovery map[string]any
	resp, err := http.Get(srv.URL + "/.well-known/openid-configuration")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&discovery); err != nil {
		t.Fatal(err)
	}
	if _, ok := discovery["end_session_endpoint"]; ok {
		t.Errorf("discovery has end_session_endpoint: %v", discovery)
	}
	resp, err = noRedirects.Get(srv.URL + "/end_session")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("/end_session status %d, want 404", resp.StatusCode)
	}
}

func TestIssuerWithPath(t *testing.T) {
	srv := httptest.NewUnstartedServer(nil)
	cfg := testConfig()
	cfg.Issuer = "http://" + srv.Listener.Addr().String() + "/oidc"
	p, err := mockoidc.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.Config.Handler = p.Handler()
	srv.Start()
	defer srv.Close()

	rp := newRelyingParty(t, p.Issuer())
	pkce := oauth2.GenerateVerifier()
	u, _ := url.Parse(rp.oauth.AuthCodeURL("s", oauth2.S256ChallengeOption(pkce)))
	q := u.Query()
	q.Set("sub", "user-1")
	resp, err := noRedirects.Get(p.Issuer() + "/test/authorize?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	code := callbackQuery(t, resp).Get("code")
	tok, err := rp.oauth.Exchange(context.Background(), code, oauth2.VerifierOption(pkce))
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if _, err := rp.verifier.Verify(context.Background(), tok.Extra("id_token").(string)); err != nil {
		t.Fatalf("verify: %v", err)
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	cases := map[string]func(*mockoidc.Config){
		"no issuer":       func(c *mockoidc.Config) { c.Issuer = "" },
		"relative issuer": func(c *mockoidc.Config) { c.Issuer = "/oidc" },
		"issuer query":    func(c *mockoidc.Config) { c.Issuer = "http://x.test?a=b" },
		"no client id":    func(c *mockoidc.Config) { c.ClientID = "" },
		"no secret":       func(c *mockoidc.Config) { c.ClientSecret = "" },
		"no redirect":     func(c *mockoidc.Config) { c.RedirectURIs = nil },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig()
			cfg.Issuer = "http://localhost:8092"
			mutate(&cfg)
			if _, err := mockoidc.New(cfg); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}
