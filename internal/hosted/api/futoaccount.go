package api

import (
	"html/template"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"futo-notes-server/internal/hosted/config"
)

const (
	// accountPath manages the FUTO account (Clerk's UserProfile) in the
	// browser; accountSignOutPath ends the browser's FUTO account session.
	// Neither needs a Notes session: apps open them too.
	accountPath        = "/account"
	accountSignOutPath = accountPath + "/sign-out"
	// signInAgainPath is the dashboard sign-in after signing out: the
	// provider shows its sign-in rather than reuse a session it still has.
	signInAgainPath = "/api/auth/oidc/start?prompt=login"
)

// clerkSources are the sources Clerk documents for clerk-js
// (clerk.com/docs/security/clerk-csp), {frontend API} standing for the
// instance's host: clerk-js and its UI bundle load from the Frontend API
// and talk to it; bot protection runs Cloudflare Turnstile in a frame and
// fraud protection talks to *.protect.clerk.com on any port; avatars come
// from img.clerk.com; the components inject their styles at run time and
// start workers from blob: URLs.
var clerkSources = [][2]string{
	{"script-src", "https://{frontend API} https://challenges.cloudflare.com https://*.protect.clerk.com"},
	{"style-src", "'unsafe-inline'"},
	{"img-src", "https://img.clerk.com"},
	{"connect-src", "https://{frontend API} https://*.protect.clerk.com:*"},
	{"frame-src", "https://challenges.cloudflare.com https://*.protect.clerk.com"},
	{"worker-src", "'self' blob:"},
}

// clerkCSP is policy widened by clerkSources for the Clerk instance whose
// Frontend API is frontendAPI, for the pages that load clerk-js and only
// them.
func clerkCSP(policy, frontendAPI string) string {
	type directive struct {
		name    string
		sources []string
	}
	var directives []directive
	for d := range strings.SplitSeq(policy, "; ") {
		fields := strings.Fields(d)
		directives = append(directives, directive{fields[0], fields[1:]})
	}
	for _, add := range clerkSources {
		sources := strings.Fields(strings.ReplaceAll(add[1], "{frontend API}", frontendAPI))
		i := slices.IndexFunc(directives, func(d directive) bool { return d.name == add[0] })
		if i < 0 {
			// New fetch directives go before the navigation and document
			// ones, which the policies end with.
			i = slices.IndexFunc(directives, func(d directive) bool { return d.name == "form-action" })
			directives = slices.Insert(directives, i, directive{name: add[0]})
		}
		directives[i].sources = append(directives[i].sources, sources...)
	}
	parts := make([]string, len(directives))
	for i, d := range directives {
		parts[i] = strings.Join(append([]string{d.name}, d.sources...), " ")
	}
	return strings.Join(parts, "; ")
}

// futoAccountView is what the FUTO account pages show.
type futoAccountView struct {
	// Sub is the subject the browser's Clerk session must belong to; ""
	// accepts any.
	Sub string
	// ReturnURL is the app's redirect_uri with its state, where Done (or a
	// finished sign-out) sends the browser; "" when no app asked. It was
	// checked as an app redirect, and may use the app's custom scheme,
	// which html/template would otherwise refuse.
	ReturnURL template.URL
	// SignInURL signs in to the dashboard again after signing out.
	SignInURL string
}

// appReturn reads the redirect_uri and state an app passes to be sent back
// to, checked as GET /api/auth/oidc/start checks them, and returns where to
// send the browser: "" without redirect_uri. It answers 400 and returns
// false when redirect_uri is not an allowed app redirect.
func (s *Server) appReturn(w http.ResponseWriter, r *http.Request) (string, bool) {
	q := r.URL.Query()
	redirect := q.Get("redirect_uri")
	if redirect == "" {
		return "", true
	}
	if !allowedAppRedirect(redirect, s.cfg.AppRedirectSchemes) {
		renderDashboardError(w, r, http.StatusBadRequest, "This link cannot send you back to the app. Start again from the app.")
		return "", false
	}
	return appRedirectURL(redirect, q.Get("state"), nil), true
}

// clerk returns the Clerk instance pages load clerk-js from, or nil
// without CLERK_PUBLISHABLE_KEY.
func (s *Server) clerk() *config.Clerk {
	if s.cfg.Clerk.PublishableKey == "" {
		return nil
	}
	return &s.cfg.Clerk
}

// handleAccountPage serves GET /account, where the browser manages its FUTO
// account in Clerk's UserProfile, as a modal. The page signs in to Clerk
// first when the browser has no Clerk session, and with ?sub= refuses one of
// another account, offering to sign out of it. Done goes back to the app's
// redirect_uri when one was given. Without a publishable key it redirects to
// ACCOUNT_URL, Clerk's Account Portal, or answers 404.
func (s *Server) handleAccountPage(w http.ResponseWriter, r *http.Request) {
	returnURL, ok := s.appReturn(w, r)
	if !ok {
		return
	}
	clerk := s.clerk()
	if clerk == nil {
		if s.cfg.AccountURL == "" {
			renderDashboardError(w, r, http.StatusNotFound, "Managing your FUTO account is not available here.")
			return
		}
		http.Redirect(w, r, s.cfg.AccountURL, http.StatusFound)
		return
	}
	renderDashboard(w, r, "account", dashboardView{Clerk: clerk, FUTOAccount: &futoAccountView{
		Sub:       r.URL.Query().Get("sub"),
		ReturnURL: template.URL(returnURL),
	}})
}

// handleAccountSignOutPage serves GET /account/sign-out, which signs the
// browser out of its FUTO account (clerk.signOut) and then goes back to the
// app's redirect_uri, or says so with a link to sign in again. Signing out
// of FUTO Notes ends only the Notes session; this ends the Clerk session
// too, so the next sign-in can choose another account. Without a
// publishable key there is no Clerk session to end.
func (s *Server) handleAccountSignOutPage(w http.ResponseWriter, r *http.Request) {
	returnURL, ok := s.appReturn(w, r)
	if !ok {
		return
	}
	clerk := s.clerk()
	if clerk == nil && returnURL != "" {
		http.Redirect(w, r, returnURL, http.StatusFound)
		return
	}
	renderDashboard(w, r, "account-sign-out", dashboardView{Clerk: clerk, FUTOAccount: &futoAccountView{
		ReturnURL: template.URL(returnURL),
		SignInURL: signInAgainPath,
	}})
}

// appRedirectURL is redirect with params and, when not "", state added to
// its query. redirect was checked as an app redirect, so it parses.
func appRedirectURL(redirect, state string, params url.Values) string {
	target, _ := url.Parse(redirect)
	q := target.Query()
	maps.Copy(q, params)
	if state != "" {
		q.Set("state", state)
	}
	target.RawQuery = q.Encode()
	return target.String()
}
