// Package auth checks the Bearer tokens the API mints for the storage
// service: access tokens on /blobs, admin tokens on /internal. Uploads also
// need an access token's write scope.
package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/golang-jwt/jwt/v5"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/hlog"

	"futo-notes-server/internal/hostedauth"
	"futo-notes-server/internal/httputil"
)

// Token kinds, as reported to OnFailure.
const (
	kindAccess = "access"
	kindAdmin  = "admin"
)

// Failure reasons, as reported to OnFailure.
const (
	reasonMissing = "missing"
	reasonExpired = "expired"
	reasonInvalid = "invalid"
)

// OnFailure is told about every rejected request.
type OnFailure func(ctx context.Context, kind, reason string)

type contextKey struct{}

// UserID returns the user the request's access token names. It panics outside
// an Access-protected route, which would be a routing bug.
func UserID(ctx context.Context) string {
	return ctx.Value(contextKey{}).(hostedauth.AccessToken).UserID
}

// Reads reports whether the request's access token may download the
// user's blob key: an agent's reads only the blobs the API granted it. It
// panics outside an Access-protected route.
func Reads(ctx context.Context, key string) bool {
	return ctx.Value(contextKey{}).(hostedauth.AccessToken).Reads(key)
}

// codeWriteNotAllowed answers an upload with a read-only access token: the
// account has no subscription, so it may read its blobs but not add any.
const codeWriteNotAllowed = "write_not_allowed"

// RequireWrite refuses requests whose access token may only read. It must
// run inside Access.
func RequireWrite(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !r.Context().Value(contextKey{}).(hostedauth.AccessToken).Write {
			httputil.WriteError(w, r, http.StatusForbidden, codeWriteNotAllowed, "This access token may only read")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Access admits requests carrying a valid access token for this region and
// stores its user for UserID and on the request logger.
func Access(v *hostedauth.Verifier, onFailure OnFailure) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, ok := bearer(w, r, kindAccess, onFailure)
			if !ok {
				return
			}
			access, err := v.VerifyAccess(token)
			if err != nil {
				reject(w, r, kindAccess, err, onFailure)
				return
			}
			// Mutate the request logger in place: the access log line is
			// written through the outer request's logger, so this is what puts
			// the user on it.
			hlog.FromRequest(r).UpdateContext(func(c zerolog.Context) zerolog.Context {
				return c.Str("user_id", access.UserID)
			})
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), contextKey{}, access)))
		})
	}
}

// Admin admits requests carrying a valid admin token for this region.
func Admin(v *hostedauth.Verifier, onFailure OnFailure) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, ok := bearer(w, r, kindAdmin, onFailure)
			if !ok {
				return
			}
			if err := v.VerifyAdmin(token); err != nil {
				reject(w, r, kindAdmin, err, onFailure)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// codeInvalidToken answers a token that is expired, for another region, of
// the wrong kind, or otherwise invalid.
const codeInvalidToken = "invalid_token"

func bearer(w http.ResponseWriter, r *http.Request, kind string, onFailure OnFailure) (string, bool) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		onFailure(r.Context(), kind, reasonMissing)
		httputil.WriteError(w, r, http.StatusUnauthorized, httputil.CodeUnauthorized, "Expected Bearer token")
		return "", false
	}
	return token, true
}

func reject(w http.ResponseWriter, r *http.Request, kind string, err error, onFailure OnFailure) {
	reason := reasonInvalid
	if errors.Is(err, jwt.ErrTokenExpired) {
		reason = reasonExpired
	}
	hlog.FromRequest(r).Info().Err(err).Str("token_kind", kind).Msg("rejected token")
	onFailure(r.Context(), kind, reason)
	httputil.WriteError(w, r, http.StatusUnauthorized, codeInvalidToken, "Invalid token")
}
