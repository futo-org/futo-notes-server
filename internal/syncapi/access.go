package syncapi

import (
	"maps"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"futo-notes-server/internal/auth"
)

// AccessPublic marks the /api routes that need no session at all.
const AccessPublic auth.Access = "public"

// RouteAccess is the least access each /api route needs, keyed by method and
// full route pattern ("GET /api/collections/{id}"); HEAD shares GET's entry.
// A route missing from it is full-only, so letting an agent session reach a
// new route is a conscious choice.
type RouteAccess map[string]auth.Access

// sharedRouteAccess covers the routes both servers serve: the sync contract
// without blob bytes, agent pairing and the session list.
var sharedRouteAccess = RouteAccess{
	"POST /api/invites/redeem": AccessPublic,

	"GET /api/auth":                                           auth.AccessRead,
	"POST /api/auth/logout":                                   auth.AccessRead,
	"GET /api/collections":                                    auth.AccessRead,
	"GET /api/collections/{id}":                               auth.AccessRead,
	"GET /api/collections/{id}/key":                           auth.AccessRead,
	"GET /api/collections/{id}/objects":                       auth.AccessRead,
	"GET /api/collections/{id}/objects/{objectId}":            auth.AccessRead,
	"GET /api/collections/{id}/create-mutations/{mutationId}": auth.AccessRead,
	"GET /api/sync/events":                                    auth.AccessRead,
	"POST /api/collections":                                   auth.AccessWrite,
	"POST /api/collections/{id}/objects":                      auth.AccessWrite,
	"PUT /api/collections/{id}/objects/{objectId}":            auth.AccessWrite,
	"DELETE /api/collections/{id}/objects/{objectId}":         auth.AccessWrite,
	"PUT /api/collections/{id}/key":                           auth.AccessFull,
	"DELETE /api/collections/{id}":                            auth.AccessFull,
	"POST /api/invites":                                       auth.AccessFull,
	"GET /api/invites":                                        auth.AccessFull,
	"GET /api/invites/{id}":                                   auth.AccessFull,
	"DELETE /api/invites/{id}":                                auth.AccessFull,
	"GET /api/sessions":                                       auth.AccessFull,
	"DELETE /api/sessions/{id}":                               auth.AccessFull,
}

// NewRouteAccess returns the shared routes' entries plus a server's own.
func NewRouteAccess(own RouteAccess) RouteAccess {
	t := make(RouteAccess, len(sharedRouteAccess)+len(own))
	maps.Copy(t, sharedRouteAccess)
	maps.Copy(t, own)
	return t
}

// Need returns the least access r's matched route needs: its entry, or full.
// Call it once chi has matched the route.
func (t RouteAccess) Need(r *http.Request) auth.Access {
	method := r.Method
	if method == http.MethodHead {
		method = http.MethodGet
	}
	if need, ok := t[method+" "+chi.RouteContext(r.Context()).RoutePattern()]; ok {
		return need
	}
	return auth.AccessFull
}

// Permits reports whether session may use r's matched route: its access
// reaches the route's entry, and a route about one collection names a
// collection the session reaches (an agent's own).
func (t RouteAccess) Permits(r *http.Request, session *auth.Session) bool {
	need := t.Need(r)
	return need == AccessPublic || session.Access.Permits(need) && reachesCollection(r, session)
}

// collectionRoute starts the pattern of every route about one collection.
const collectionRoute = "/api/collections/{id}"

// reachesCollection reports whether session reaches the collection r's
// matched route is about, if it is about one.
func reachesCollection(r *http.Request, session *auth.Session) bool {
	pattern := chi.RouteContext(r.Context()).RoutePattern()
	if pattern != collectionRoute && !strings.HasPrefix(pattern, collectionRoute+"/") {
		return true
	}
	return session.Reaches(r.PathValue("id"))
}

// WriteForbiddenForAccess answers a request whose session's access does not
// reach the route.
func WriteForbiddenForAccess(w http.ResponseWriter) {
	WriteCodedError(w, http.StatusForbidden, "forbidden_for_access", "this session can't do that")
}

// RequireAccess answers 403 to a session whose access does not reach the
// matched route's entry in t, or that does not reach its collection. Mount it
// behind the authentication middleware, inline with the routes (chi's With),
// so the route is matched when it runs; a public route passes with or without
// a session.
func RequireAccess(t RouteAccess) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if t.Need(r) != AccessPublic && !t.Permits(r, SessionFrom(r)) {
				WriteForbiddenForAccess(w)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
