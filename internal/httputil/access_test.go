package httputil

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLogPathRedactsPairingTokens(t *testing.T) {
	for target, want := range map[string]string{
		"/pair/secret-token":           "/pair/[redacted]",
		"/pair/secret-token/extra":     "/pair/[redacted]",
		"/PAIR/secret-token":           "/pair/[redacted]",
		"//pair//secret-token":         "/pair/[redacted]",
		"/./x/../pair/secret-token":    "/pair/[redacted]",
		"/pair/":                       "/pair/",
		"/api/invites/redeem":          "/api/invites/redeem",
		"/api/collections/abc/objects": "/api/collections/abc/objects",
		"/pairings/secret":             "/pairings/secret",
	} {
		r := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
		r.URL.Path = target
		if got := LogPath(r); got != want {
			t.Errorf("LogPath(%q) = %q, want %q", target, got, want)
		}
	}
}
