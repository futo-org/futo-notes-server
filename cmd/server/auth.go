package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"futo-notes-server/internal/auth"
	"futo-notes-server/internal/config"
	"futo-notes-server/internal/db"
	"futo-notes-server/internal/events"
	"futo-notes-server/internal/syncapi"
)

// The login endpoint for each auth mode. Only the active mode's path is
// routed, and it is the one /api/ path reachable without a session.
const (
	devLoginPath      = "/api/auth/dev/login"
	passwordLoginPath = "/api/auth/password/login"
	// redeemPath is where an agent redeems an invite, with no session.
	redeemPath = "/api" + syncapi.RedeemPattern
)

// loginPath returns the login endpoint of mode, or "" for an unknown mode.
func loginPath(mode config.AuthMode) string {
	switch mode {
	case config.AuthModeDev:
		return devLoginPath
	case config.AuthModePassword:
		return passwordLoginPath
	}
	return ""
}

// requireAuth guards every /api/* route except the login path for the active
// auth mode and POST to the redeem path, which pass through without looking at
// credentials so that a stale session never blocks logging in or pairing.
//
// The exemption compares the decoded request path rather than registering the
// login route ahead of this middleware: the router keeps an escaped slash inside
// its segment, so a route would stop exempting spellings such as
// "/api/auth/dev%2Flogin", which skip authentication and reach the plain-text
// 404.
func requireAuth(cfg config.Config, database *db.DB, next http.Handler) http.Handler {
	publicPath := loginPath(cfg.AuthMode)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if publicPath != "" && r.URL.Path == publicPath ||
			r.Method == http.MethodPost && r.URL.Path == redeemPath {
			next.ServeHTTP(w, r)
			return
		}

		token := syncapi.SessionToken(r)
		if token == "" {
			syncapi.WriteUnauthorized(w)
			return
		}

		session, err := auth.ValidateSession(r.Context(), database, token)
		if errors.Is(err, auth.ErrNoSession) {
			syncapi.WriteInvalidSession(w)
			return
		}
		if err != nil {
			syncapi.ServerError(w, r, "validating session", err)
			return
		}

		next.ServeHTTP(w, r.WithContext(syncapi.WithSession(r.Context(), session)))
	})
}

type devLoginRequest struct {
	Email string `json:"email"`
	Name  string `json:"name"`
	loginDevice
}

// loginDevice is what a logging-in app may tell about its device. Old apps
// send neither field.
type loginDevice struct {
	DeviceName string `json:"device_name"`
	DeviceID   string `json:"device_id"`
}

// normalize trims the device name and checks both fields' lengths. Its
// errors are the client-facing 400 messages.
func (d *loginDevice) normalize() error {
	d.DeviceName = strings.TrimSpace(d.DeviceName)
	if utf8.RuneCountInString(d.DeviceName) > auth.MaxDeviceName {
		return errors.New("device_name is too long")
	}
	if utf8.RuneCountInString(d.DeviceID) > auth.MaxDeviceID {
		return errors.New("device_id is too long")
	}
	return nil
}

// decodeDevLogin reads and normalizes a dev login body. Its errors are the
// client-facing 400 messages.
func decodeDevLogin(r *http.Request) (devLoginRequest, error) {
	var body devLoginRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return devLoginRequest{}, errors.New("invalid json")
	}
	body.Email = strings.ToLower(strings.TrimSpace(body.Email))
	body.Name = strings.TrimSpace(body.Name)
	if body.Email == "" {
		return devLoginRequest{}, errors.New("email is required")
	}
	if body.Name == "" {
		body.Name, _, _ = strings.Cut(body.Email, "@")
	}
	if body.Name == "" {
		return devLoginRequest{}, errors.New("email is required")
	}
	if err := body.normalize(); err != nil {
		return devLoginRequest{}, err
	}
	return body, nil
}

// loginResponse is the body of a successful login. The token is also set as
// the session cookie.
type loginResponse struct {
	Token string    `json:"token"`
	User  auth.User `json:"user"`
}

// startSession opens a session for user on device, sets the session cookie
// and writes the login response. The sessions it replaces, the user's others
// on the same device, end with their sync event streams. action names the
// login flow in error logs.
func startSession(w http.ResponseWriter, r *http.Request, cfg config.Config, database *db.DB, hub *events.Hub,
	action string, user auth.User, device loginDevice) {
	token, replaced, err := auth.LoginSession(r.Context(), database, user.ID, auth.NewSession{
		DeviceName: device.DeviceName,
		DeviceID:   device.DeviceID,
		IP:         syncapi.RemoteIP(r),
		UserAgent:  r.UserAgent(),
	})
	if err != nil {
		syncapi.ServerError(w, r, action+": creating session", err)
		return
	}
	for _, sessionID := range replaced {
		hub.End(events.SessionEnd{UserID: user.ID, SessionID: sessionID})
	}
	syncapi.SetSessionCookie(w, token, int(auth.SessionTTL.Seconds()), cfg.CookieSecure)
	syncapi.WriteJSON(w, http.StatusOK, loginResponse{Token: token, User: user})
}

func handleDevLogin(cfg config.Config, database *db.DB, hub *events.Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := decodeDevLogin(r)
		if err != nil {
			syncapi.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}

		u, err := auth.UpsertUserByEmail(r.Context(), database, body.Email, body.Name)
		if err != nil {
			syncapi.ServerError(w, r, "dev login: upserting user", err)
			return
		}
		startSession(w, r, cfg, database, hub, "dev login", u, body.loginDevice)
	}
}

func handlePasswordLogin(cfg config.Config, database *db.DB, hub *events.Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Password string `json:"password"`
			loginDevice
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			syncapi.WriteError(w, http.StatusBadRequest, "invalid json")
			return
		}
		if body.Password == "" {
			syncapi.WriteError(w, http.StatusBadRequest, "password is required")
			return
		}
		if err := body.normalize(); err != nil {
			syncapi.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}

		var ok bool
		switch {
		case cfg.Password != "":
			ok = auth.VerifyPlaintext(body.Password, cfg.Password)
		case cfg.PasswordHash != "":
			var err error
			ok, err = auth.VerifyScrypt(body.Password, cfg.PasswordHash)
			if err != nil {
				syncapi.ServerError(w, r, "password login", err)
				return
			}
		default:
			// config.Load rejects this, but routes also serves Configs
			// built by hand.
			syncapi.WriteError(w, http.StatusInternalServerError, "no password set")
			return
		}
		if !ok {
			syncapi.WriteError(w, http.StatusUnauthorized, "invalid password")
			return
		}

		u, err := auth.UpsertLocalUser(r.Context(), database)
		if err != nil {
			syncapi.ServerError(w, r, "password login: upserting user", err)
			return
		}
		startSession(w, r, cfg, database, hub, "password login", u, body.loginDevice)
	}
}
