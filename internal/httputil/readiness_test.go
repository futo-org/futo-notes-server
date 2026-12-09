package httputil

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The dashboard's region step times each storage service's readiness probe
// from the browser and must read the status, so a draining region is never
// picked: the probe answers any origin, serving or draining.
func TestReadinessProbeReadableCrossOrigin(t *testing.T) {
	var rd Readiness
	h := rd.Wrap(http.NotFoundHandler())
	probe := func() *http.Response {
		req := httptest.NewRequest(http.MethodGet, ReadyPath, nil)
		req.Header.Set("Origin", "https://notes.example")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Result()
	}

	for _, phase := range []struct {
		name   string
		status int
	}{{"serving", http.StatusOK}, {"draining", http.StatusServiceUnavailable}} {
		if phase.status == http.StatusServiceUnavailable {
			rd.BeginDrain()
		}
		res := probe()
		if res.StatusCode != phase.status {
			t.Errorf("%s: status = %d, want %d", phase.name, res.StatusCode, phase.status)
		}
		if got := res.Header.Get("Access-Control-Allow-Origin"); got != "*" {
			t.Errorf("%s: Access-Control-Allow-Origin = %q, want *", phase.name, got)
		}
	}
}
