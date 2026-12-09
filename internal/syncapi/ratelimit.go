package syncapi

import (
	"net/http"
	"strconv"
	"time"

	"futo-notes-server/internal/auth"
)

// RateLimited rejects over-limit requests with a 429 before next runs, keyed
// on the client address (RemoteIP).
func RateLimited(limiter *auth.RateLimiter, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ok, retryAfter := limiter.Allow(RemoteIP(r), time.Now())
		if !ok {
			secs := max(int((retryAfter+time.Second-1)/time.Second), 1)
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			WriteError(w, http.StatusTooManyRequests, "too many requests")
			return
		}
		next(w, r)
	}
}
