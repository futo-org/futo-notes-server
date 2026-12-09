package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"futo-notes-server/internal/db"
)

func TestDevUIIncludesRecurringJobPanel(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/dev", nil)
	response := httptest.NewRecorder()
	dialect, err := db.ParseDialect("sqlite:/var/lib/futo/notes.db")
	if err != nil {
		t.Fatal(err)
	}
	handleDevUI(db.Wrap(nil, dialect))(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.Code)
	}
	body := response.Body.String()
	for _, text := range []string{
		"/api/auth/dev/login",
		"passwordless login",
		"/dev/panic",
		"Connection",
		"the same recurring jobs used by the hourly and six-hour timers",
		"/dev/jobs/sessions",
		"/dev/jobs/reconciliation",
		"/dev/jobs/mutation-results",
		"/dev/jobs/blob-gc",
		"Run now",
		"sqlite: /var/lib/futo/notes.db",
	} {
		if !strings.Contains(body, text) {
			t.Fatalf("dev UI does not contain %q", text)
		}
	}
}

func TestHandleDevJobReturnsCountsAndErrors(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		handler := handleDevJob(func(context.Context) (map[string]int, error) {
			return map[string]int{"reaped": 3}, nil
		})
		response := httptest.NewRecorder()
		handler(response, httptest.NewRequest(http.MethodPost, "/dev/jobs/sessions", nil))
		if response.Code != http.StatusOK || response.Body.String() != "{\"reaped\":3}\n" {
			t.Fatalf("response = %d %q", response.Code, response.Body.String())
		}
	})

	t.Run("error preserves partial counts", func(t *testing.T) {
		handler := handleDevJob(func(context.Context) (map[string]int, error) {
			return map[string]int{"rows_purged": 2}, errors.New("disk unavailable")
		})
		response := httptest.NewRecorder()
		handler(response, httptest.NewRequest(http.MethodPost, "/dev/jobs/blob-gc", nil))
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", response.Code)
		}
		body := response.Body.String()
		if !strings.Contains(body, `"rows_purged":2`) || !strings.Contains(body, `"error":"disk unavailable"`) {
			t.Fatalf("body = %q", body)
		}
	})
}

// TestDevUIDrawsAFreshInviteToken keeps the demo from shipping a usable invite
// token: pressing Send on the invite form must not create an invite anyone
// who has read this page can redeem.
func TestDevUIDrawsAFreshInviteToken(t *testing.T) {
	response := httptest.NewRecorder()
	dialect, err := db.ParseDialect("sqlite:/var/lib/futo/notes.db")
	if err != nil {
		t.Fatal(err)
	}
	handleDevUI(db.Wrap(nil, dialect))(response, httptest.NewRequest(http.MethodGet, "/dev", nil))
	body := response.Body.String()
	if token := regexp.MustCompile(`"token": ?"[A-Za-z0-9_-]{43}"`).FindString(body); token != "" {
		t.Fatalf("the dev UI ships a valid invite token: %s", token)
	}
	if !strings.Contains(body, "crypto.getRandomValues(new Uint8Array(32))") {
		t.Fatal("the dev UI does not draw invite tokens from crypto.getRandomValues")
	}
}
