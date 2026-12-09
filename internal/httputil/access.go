package httputil

import (
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/rs/zerolog/hlog"
)

// LogAccess writes the access log line for a finished request, naming its chi
// route pattern, or its path when no route matched. It is the callback of
// hlog.AccessHandler.
func LogAccess(r *http.Request, status, size int, duration time.Duration) {
	route := ""
	if rctx := chi.RouteContext(r.Context()); rctx != nil {
		route = rctx.RoutePattern()
	}
	if route == "" {
		route = LogPath(r)
	}
	hlog.FromRequest(r).Info().
		Int("status", status).
		Int("size", size).
		Dur("duration", duration).
		Str("method", r.Method).
		Str("path", LogPath(r)).
		Msgf("%s %s (%d)", r.Method, route, status)
}

// pairPrefix starts a pairing link's path, whose last segment is an invite
// token: the token alone redeems the invite.
const pairPrefix = "/pair/"

// LogPath is r's path as logs may record it: a pairing link's token is
// replaced, matched or not, under any spelling that cleans or case-folds to
// /pair/.
func LogPath(r *http.Request) string {
	cleaned := path.Clean("/" + r.URL.Path)
	if strings.HasPrefix(strings.ToLower(cleaned), pairPrefix) {
		return pairPrefix + "[redacted]"
	}
	return r.URL.Path
}
