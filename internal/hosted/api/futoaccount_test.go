package api_test

import (
	"maps"
	"net/http"
	"net/url"
	"testing"

	"futo-notes-server/internal/hosted/billing"
	"futo-notes-server/internal/hosted/config"
)

// testClerk is a Clerk instance whose Frontend API is clerk.example.test.
var testClerk = config.Clerk{PublishableKey: "pk_test_Y2xlcmsuZXhhbXBsZS50ZXN0JA", FrontendAPI: "clerk.example.test"}

// clerkCSP is dashboardCSP with what Clerk documents for clerk-js, for
// testClerk.
const clerkCSP = "default-src 'none'; " +
	"script-src 'self' https://clerk.example.test https://challenges.cloudflare.com https://*.protect.clerk.com; " +
	"style-src 'self' 'unsafe-inline'; img-src 'self' https://img.clerk.com; font-src 'self'; " +
	"connect-src 'self' https://clerk.example.test https://*.protect.clerk.com:*; " +
	"frame-src https://challenges.cloudflare.com https://*.protect.clerk.com; worker-src 'self' blob:; " +
	"form-action 'self'; base-uri 'none'; frame-ancestors 'none'"

// startLocation starts a sign-in with query and returns the provider
// authorization URL's query.
func startLocation(t *testing.T, c *client, query url.Values) url.Values {
	t.Helper()
	start := c.do(http.MethodGet, "/api/auth/oidc/start?"+query.Encode(), nil)
	location, err := url.Parse(start.header.Get("Location"))
	if start.status != http.StatusFound || err != nil {
		t.Fatalf("start %v = %d %s", query, start.status, start.body)
	}
	return location.Query()
}

func TestSignInPrompt(t *testing.T) {
	h := newHarness(t)
	app := url.Values{"redirect_uri": {"http://127.0.0.1:43123/callback"}, "code_challenge": {challenge}, "state": {"app-state"}}
	withPrompt := maps.Clone(app)
	withPrompt.Set("prompt", "login")

	// Without prompt the provider may reuse its session; with prompt=login
	// it shows its sign-in, but nothing asks for a fresh authentication.
	if q := startLocation(t, h.client(), nil); q.Has("prompt") || q.Has("max_age") {
		t.Fatalf("plain start sends %v", q)
	}
	for _, query := range []url.Values{{"prompt": {"login"}}, withPrompt} {
		if q := startLocation(t, h.client(), query); q.Get("prompt") != "login" || q.Has("max_age") {
			t.Fatalf("start %v sends %v, want prompt=login without max_age", query, q)
		}
	}
	// reauthenticate=true sends both.
	if q := startLocation(t, h.client(), url.Values{"reauthenticate": {"true"}}); q.Get("prompt") != "login" || q.Get("max_age") != "0" {
		t.Fatalf("reauthenticating start sends %v", q)
	}

	// A prompt=login sign-in completes as any other, for the dashboard and
	// an app, and the account carries its sub.
	sub := h.newSub()
	browser := h.client()
	res := browser.do(http.MethodGet, browser.authorize(browser.do(http.MethodGet, "/api/auth/oidc/start?prompt=login", nil), sub), nil)
	expectRedirect(t, res, "/dashboard")
	if a := browser.account(); a.Sub != sub {
		t.Fatalf("account sub = %q, want %q", a.Sub, sub)
	}
	appBrowser := h.client()
	back := appBrowser.do(http.MethodGet, appBrowser.authorize(appBrowser.do(http.MethodGet, "/api/auth/oidc/start?"+withPrompt.Encode(), nil), sub), nil)
	if code, err := url.Parse(back.header.Get("Location")); back.status != http.StatusFound || err != nil || code.Query().Get("code") == "" {
		t.Fatalf("app callback = %d %v", back.status, back.header)
	}

	for _, prompt := range []string{"none", "consent", "LOGIN", "login consent"} {
		expectHostedError(t, h.client().do(http.MethodGet, "/api/auth/oidc/start?"+url.Values{"prompt": {prompt}}.Encode(), nil),
			http.StatusBadRequest, "invalid_request")
	}
}

// expectPage checks a FUTO account page: 200 HTML under csp, with parts.
func expectPage(t *testing.T, res response, csp string, parts ...string) {
	t.Helper()
	if res.status != http.StatusOK || res.header.Get("Content-Security-Policy") != csp || res.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("page = %d %v %s, want 200 under %q", res.status, res.header, res.body, csp)
	}
	expectContains(t, res, parts...)
}

func TestFUTOAccountPagesWithClerk(t *testing.T) {
	h := newHarnessWith(t, func(c *config.Config) {
		c.Clerk = testClerk
		c.AccountURL = "https://accounts.example.test/user"
	})
	browser := h.client()
	clerkJS := `<script src="https://clerk.example.test/npm/@clerk/clerk-js@6/dist/clerk.browser.js" data-clerk-publishable-key="` +
		testClerk.PublishableKey + `" crossorigin="anonymous" defer></script>`
	clerkUI := `<script src="https://clerk.example.test/npm/@clerk/ui@1/dist/ui.browser.js" crossorigin="anonymous" defer></script>`

	// /account loads clerk-js, names the account to check, and has Done go
	// back to the app with its state.
	res := browser.do(http.MethodGet, "/account?"+url.Values{
		"sub": {"user_123"}, "redirect_uri": {appScheme + "://account"}, "state": {"s1"},
	}.Encode(), nil)
	expectPage(t, res, clerkCSP, clerkUI, clerkJS, `<script src="/dashboard/static/account.js" defer></script>`,
		`data-clerk-account data-sub="user_123"`, `This browser is signed in to a different FUTO account`,
		`data-clerk-sign-out>`, `<a class="button secondary" href="`+appScheme+`://account?state=s1">Done</a>`)
	expectLacks(t, res, "you can close this tab")
	// Without an app to go back to, the tab is closed instead.
	res = browser.do(http.MethodGet, "/account", nil)
	expectPage(t, res, clerkCSP, `data-clerk-account data-sub=""`, "you can close this tab")
	expectLacks(t, res, ">Done</a>")

	// /account/sign-out signs out with clerk-js, then goes back to the app.
	res = browser.do(http.MethodGet, "/account/sign-out?"+url.Values{
		"redirect_uri": {"http://127.0.0.1:43123/signed-out"}, "state": {"s2"},
	}.Encode(), nil)
	expectPage(t, res, clerkCSP, clerkJS, `data-clerk-sign-out-page data-return-url="http://127.0.0.1:43123/signed-out?state=s2"`,
		`Signing out of your FUTO account in this browser.`)
	res = browser.do(http.MethodGet, "/account/sign-out", nil)
	expectPage(t, res, clerkCSP, clerkJS, `data-return-url=""`, `Signed out of FUTO Notes`,
		`Signed out of your FUTO account in this browser.`, `<a class="button" href="/api/auth/oidc/start?prompt=login">Sign in to FUTO Notes</a>`)

	// The dashboard opens the FUTO account in place, for the session's
	// account; only the overview loads clerk-js.
	sub := h.newSub()
	dashboard := h.dashboardLogin(sub)
	dashboard.expect(http.MethodPut, "/api/account/region", map[string]string{"region_id": "us-east"}, http.StatusOK)
	expectPage(t, dashboard.do(http.MethodGet, "/dashboard", nil), clerkCSP, clerkJS,
		`<button type="button" class="secondary" data-clerk-profile data-sub="`+sub+`">Manage FUTO account</button>`)
	devices := dashboard.do(http.MethodGet, "/dashboard/devices", nil)
	expectPage(t, devices, dashboardCSP)
	expectLacks(t, devices, "clerk.example.test")
	// Signing out of the dashboard goes on to sign out of the FUTO account.
	expectRedirect(t, dashboard.submit("/dashboard/sign-out", nil), "/account/sign-out")

	for _, path := range []string{"/account", "/account/sign-out"} {
		for _, redirect := range []string{"https://evil.test/cb", "http://localhost:43123/cb", "http://127.0.0.1/cb",
			"org.unknown://cb", appScheme + "://cb#fragment", "javascript:alert(1)"} {
			res := browser.do(http.MethodGet, path+"?"+url.Values{"redirect_uri": {redirect}, "state": {"s"}}.Encode(), nil)
			expectRenderedError(t, res, http.StatusBadRequest)
			if res.header.Get("Content-Security-Policy") != dashboardCSP {
				t.Errorf("%s with redirect_uri %s: CSP %q", path, redirect, res.header.Get("Content-Security-Policy"))
			}
		}
	}
}

func TestFUTOAccountPagesWithoutClerk(t *testing.T) {
	portal := newHarnessWith(t, func(c *config.Config) { c.AccountURL = "https://accounts.example.test/user" })
	browser := portal.client()

	// /account is the Account Portal's page, or nothing.
	res := browser.do(http.MethodGet, "/account?sub=user_123&redirect_uri="+url.QueryEscape(appScheme+"://account"), nil)
	if res.status != http.StatusFound || res.header.Get("Location") != "https://accounts.example.test/user" {
		t.Fatalf("/account = %d %v", res.status, res.header)
	}
	expectRenderedError(t, browser.do(http.MethodGet, "/account?redirect_uri=https://evil.test/", nil), http.StatusBadRequest)
	sub := portal.newSub()
	dashboard := portal.dashboardLogin(sub)
	dashboard.expect(http.MethodPut, "/api/account/region", map[string]string{"region_id": "us-east"}, http.StatusOK)
	overview := dashboard.do(http.MethodGet, "/dashboard", nil)
	expectPage(t, overview, dashboardCSP,
		`<a class="button secondary" href="https://accounts.example.test/user" target="_blank" rel="noopener">Manage FUTO account</a>`)
	expectLacks(t, overview, "data-clerk-profile", "clerk-js")

	h := newHarness(t)
	browser = h.client()
	expectRenderedError(t, browser.do(http.MethodGet, "/account", nil), http.StatusNotFound)
	dashboard = h.regionBrowser()
	expectLacks(t, dashboard.expect(http.MethodGet, "/dashboard", nil, http.StatusOK), "Manage FUTO account")

	// /account/sign-out has no Clerk session to end: straight back to the
	// app, or the signed-out page.
	res = browser.do(http.MethodGet, "/account/sign-out?"+url.Values{
		"redirect_uri": {appScheme + "://signed-out"}, "state": {"s"},
	}.Encode(), nil)
	if res.status != http.StatusFound || res.header.Get("Location") != appScheme+"://signed-out?state=s" {
		t.Fatalf("/account/sign-out = %d %v", res.status, res.header)
	}
	res = browser.do(http.MethodGet, "/account/sign-out", nil)
	expectPage(t, res, dashboardCSP, `Signed out of FUTO Notes`, `href="/api/auth/oidc/start?prompt=login">Sign in to FUTO Notes</a>`)
	expectLacks(t, res, "clerk-js", "data-clerk-sign-out-page", "Signed out of your FUTO account")
	expectRenderedError(t, browser.do(http.MethodGet, "/account/sign-out?redirect_uri=https://evil.test/", nil), http.StatusBadRequest)
}

// TestFUTOAccountBesideCustomCheckout checks an overview that hosts both
// custom checkout and clerk-js: it is served both policies' sources.
func TestFUTOAccountBesideCustomCheckout(t *testing.T) {
	web := newFakeCustom()
	h := newHarnessWithBilling(t, func(config.Config) billing.Providers { return billing.Providers{Web: web} },
		func(c *config.Config) {
			c.WebBilling.CheckoutTokenKey = checkoutTokenKey
			c.Clerk = testClerk
		})
	overview := h.regionBrowser().expect(http.MethodGet, "/dashboard", nil, http.StatusOK)
	want := "default-src 'none'; " +
		"script-src 'self' https://js.stripe.com https://*.js.stripe.com https://clerk.example.test https://challenges.cloudflare.com https://*.protect.clerk.com; " +
		"style-src 'self' 'unsafe-inline'; img-src 'self' https://img.clerk.com; font-src 'self'; " +
		"connect-src 'self' https://api.stripe.com https://clerk.example.test https://*.protect.clerk.com:*; " +
		"frame-src https://js.stripe.com https://*.js.stripe.com https://hooks.stripe.com https://challenges.cloudflare.com https://*.protect.clerk.com; " +
		"worker-src 'self' blob:; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
	if got := overview.header.Get("Content-Security-Policy"); got != want {
		t.Fatalf("overview CSP = %q, want %q", got, want)
	}
	expectContains(t, overview, `name="checkout-host"`, `data-clerk-profile`)
}
