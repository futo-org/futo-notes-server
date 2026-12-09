package account

import (
	"context"
	"database/sql"
	"errors"
	"time"
	"uuid"

	"futo-notes-server/internal/auth"
	"futo-notes-server/internal/hosted/billing"
)

const (
	// SessionTTL is how long a hosted session lives past its last use. Every
	// use slides it, so an active device stays signed in.
	SessionTTL = 90 * 24 * time.Hour
	// touchInterval bounds how often use is written back: a session used
	// within this long of its last recorded use is not updated, so busy
	// clients do not write on every request.
	touchInterval = 10 * time.Minute
	// maxUserAgent caps the stored User-Agent.
	maxUserAgent = 512
	// MaxDeviceName is the longest device name an app may give, in
	// characters.
	MaxDeviceName = 100
)

// Principal is the caller an authenticated request acts as.
type Principal struct {
	Session auth.Session
	// RegionID is "" until the user chooses a region.
	RegionID            string
	DeletionRequestedAt *time.Time
	// PurgeAt is when a pending deletion purges the account.
	PurgeAt *time.Time
	// Entitled reports that the account has a subscription that lets it
	// write (billing.EntitledSQL).
	Entitled bool
	// AuthenticatedAt is when the session's user last proved who they are
	// to the identity provider.
	AuthenticatedAt time.Time
	// Slid reports that this authentication extended the session's expiry
	// to SessionTTL from now, so a cookie carrying the token should be
	// extended too.
	Slid bool
}

// PendingDeletion reports whether the caller's account is scheduled for
// deletion.
func (p Principal) PendingDeletion() bool { return p.DeletionRequestedAt != nil }

// execer is what creating a session needs from a database or transaction.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Device is what the device list shows for a session.
type Device struct {
	// Name is what the app calls the device, at most MaxDeviceName
	// characters; "" when it gave none, and the list falls back to UserAgent.
	Name      string
	UserAgent string
	// IP is the client's address (syncapi.RemoteIP); "" when unknown.
	IP string
}

// createSession opens a session for userID on device through q, signed in
// at authenticatedAt, and returns its raw token and id.
func (s *Store) createSession(ctx context.Context, q execer, userID string, device Device, authenticatedAt time.Time) (token, sessionID string, err error) {
	userAgent := device.UserAgent
	if len(userAgent) > maxUserAgent {
		userAgent = userAgent[:maxUserAgent]
	}
	now := s.now()
	token, sessionID = auth.GenerateToken(), uuid.NewV7().String()
	_, err = q.ExecContext(ctx, `INSERT INTO sessions
		(id, user_id, access_token_hash, expires_at, kind, access, created_at, last_used_at, user_agent, device_name, ip, authenticated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $7, $8, $9, $10, $11)`,
		sessionID, userID, auth.HashToken(token), now.Add(SessionTTL), string(auth.KindDevice), string(auth.AccessFull),
		now, userAgent, nullable(device.Name), nullable(device.IP), authenticatedAt)
	if err != nil {
		return "", "", err
	}
	return token, sessionID, nil
}

// CreateSession opens a session for userID on device, signed in at
// authenticatedAt, and returns its raw token. Only the token's hash is
// stored.
func (s *Store) CreateSession(ctx context.Context, userID string, device Device, authenticatedAt time.Time) (string, error) {
	token, _, err := s.createSession(ctx, s.database, userID, device, authenticatedAt)
	return token, err
}

// Reauthenticate records that the live session token names, if it is
// userID's, signed in again at authenticatedAt. It reports whether it was.
func (s *Store) Reauthenticate(ctx context.Context, token, userID string, authenticatedAt time.Time) (bool, error) {
	result, err := s.database.ExecContext(ctx, `UPDATE sessions SET authenticated_at = $3
		WHERE access_token_hash = $1 AND user_id = $2 AND expires_at > $4`,
		auth.HashToken(token), userID, authenticatedAt, s.now())
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// Authenticate returns the caller a raw session token names, sliding the
// session's expiry when it was last recorded in use more than touchInterval
// ago and reporting that in Principal.Slid. It returns auth.ErrNoSession for an unknown or expired token, deleting
// an expired session.
func (s *Store) Authenticate(ctx context.Context, token string) (Principal, error) {
	var p Principal
	var expiresAt, lastUsedAt time.Time
	var region, collectionID sql.NullString
	err := s.database.QueryRowContext(ctx, `SELECT s.id, s.kind, s.access, s.collection_id, s.expires_at, s.last_used_at, s.authenticated_at,
			u.id, u.email, u.name, u.region_id, u.deletion_requested_at, u.purge_at, `+billing.EntitledSQL("u.id")+`
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.access_token_hash = $1`, auth.HashToken(token)).
		Scan(&p.Session.ID, &p.Session.Kind, &p.Session.Access, &collectionID, &expiresAt, &lastUsedAt, &p.AuthenticatedAt,
			&p.Session.User.ID, &p.Session.User.Email, &p.Session.User.Name, &region, &p.DeletionRequestedAt, &p.PurgeAt, &p.Entitled)
	if errors.Is(err, sql.ErrNoRows) {
		return Principal{}, auth.ErrNoSession
	}
	if err != nil {
		return Principal{}, err
	}
	p.RegionID, p.Session.CollectionID = region.String, collectionID.String
	now := s.now()
	if !expiresAt.After(now) {
		if _, err := s.database.ExecContext(ctx, `DELETE FROM sessions WHERE id = $1`, p.Session.ID); err != nil {
			return Principal{}, err
		}
		return Principal{}, auth.ErrNoSession
	}
	if now.Sub(lastUsedAt) >= touchInterval {
		// The guard on last_used_at lets only one of several concurrent
		// requests write.
		result, err := s.database.ExecContext(ctx, `UPDATE sessions SET last_used_at = $2, expires_at = $3
			WHERE id = $1 AND last_used_at <= $4`, p.Session.ID, now, now.Add(SessionTTL), now.Add(-touchInterval))
		if err != nil {
			return Principal{}, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return Principal{}, err
		}
		p.Slid = n > 0
	}
	return p, nil
}

// SessionLive reports whether sessionID is unexpired and its account is not
// pending deletion: whether a sync event stream it opened may stay open.
func (s *Store) SessionLive(ctx context.Context, sessionID string) (bool, error) {
	var live bool
	err := s.database.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.id = $1 AND s.expires_at > $2 AND u.deletion_requested_at IS NULL)`, sessionID, s.now()).Scan(&live)
	return live, err
}
