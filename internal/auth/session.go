package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"
	"uuid"

	"futo-notes-server/internal/db"
	"futo-notes-server/internal/ids"
)

const (
	// SessionTTL is how long a device session stays valid after it is
	// created.
	SessionTTL = 7 * 24 * time.Hour
	// AgentSessionTTL is how long an agent session stays valid after it was
	// last used: every recorded use slides it.
	AgentSessionTTL = 90 * 24 * time.Hour
	// touchInterval bounds how often use is written back: a session recorded
	// in use within this long is not updated, so busy clients do not write on
	// every request.
	touchInterval = time.Hour
	// MaxDeviceName caps the device name a client gives, in characters.
	MaxDeviceName = 100
	// MaxDeviceID caps the device id a client gives, in characters.
	MaxDeviceID = 100
	// maxUserAgent caps the stored User-Agent, in bytes.
	maxUserAgent = 512
)

// ErrNoSession is returned by ValidateSession when the token matches no live
// session, and by GetSession and DeleteUserSession when the user has no such
// session.
var ErrNoSession = errors.New("no such session")

// Kind says what holds a session: a signed-in device or a paired agent.
type Kind string

// The session kinds: a login, and a redeemed invite.
const (
	KindDevice Kind = "device"
	KindAgent  Kind = "agent"
)

// Access is what a session may do. A login is full; an agent is read or
// write.
type Access string

// The access levels, each permitting what the ones below it do.
const (
	AccessFull  Access = "full"
	AccessWrite Access = "write"
	AccessRead  Access = "read"
)

// rank orders the access levels; an unknown one ranks 0.
func (a Access) rank() int {
	switch a {
	case AccessRead:
		return 1
	case AccessWrite:
		return 2
	case AccessFull:
		return 3
	}
	return 0
}

// Permits reports whether a session with access a may use a route that needs
// need. An unknown access permits nothing.
func (a Access) Permits(need Access) bool {
	return a.rank() > 0 && need.rank() > 0 && a.rank() >= need.rank()
}

// GenerateToken returns a raw session token: 32 random bytes, hex-encoded.
func GenerateToken() string {
	var b [32]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// AgentTokenPrefix starts every agent credential: its session token and, on
// the hosted API, its storage refresh tokens. Its "." is in neither the hex
// nor the base64url alphabet every other token the servers issue is drawn
// from, so no other token, a legacy refresh successor included, can start
// with it.
const AgentTokenPrefix = "fna."

// IsAgentCredential reports whether token is an agent credential: whether
// HashToken stores it apart, and a refresh successor of it is one too.
func IsAgentCredential(token string) bool {
	return strings.HasPrefix(token, AgentTokenPrefix)
}

// agentHashVersion starts the stored hash of every agent credential, making
// it one byte longer than a SHA-256.
const agentHashVersion byte = 1

// GenerateAgentToken returns a raw agent credential: AgentTokenPrefix and a
// GenerateToken.
func GenerateAgentToken() string {
	return AgentTokenPrefix + GenerateToken()
}

// HashToken returns the SHA-256 of the raw token. Only this hash is stored
// server-side. An agent credential's (IsAgentCredential) is stored after
// agentHashVersion: a server from before agent sessions looks a token up by
// the SHA-256 of whatever string the client sent and knows nothing of access
// levels, and no such digest has this length, so during a rolling deploy or
// after a rollback it never resolves an agent's credential, however the
// client spells it, to a full session or a writable storage grant.
func HashToken(raw string) []byte {
	sum := sha256.Sum256([]byte(raw))
	if IsAgentCredential(raw) {
		return append([]byte{agentHashVersion}, sum[:]...)
	}
	return sum[:]
}

// Session is a validated client session attached to authenticated requests.
type Session struct {
	ID     string
	User   User
	Kind   Kind
	Access Access
	// CollectionID is the one collection an agent session may reach; "" for
	// a device session.
	CollectionID string
}

// Reaches reports whether the session may reach collection collectionID: a
// device session reaches every collection of its user, an agent session only
// the one it was paired with.
func (s *Session) Reaches(collectionID string) bool {
	return s.Kind != KindAgent || strings.EqualFold(collectionID, s.CollectionID)
}

// ValidateSession looks up a session by hash(rawToken) and returns it with
// the attached user. It returns ErrNoSession for unknown or expired tokens;
// an expired row is deleted on presentation. A session last recorded in use
// more than touchInterval ago records this use, and an agent session's expiry
// slides to AgentSessionTTL from now.
func ValidateSession(ctx context.Context, database *db.DB, rawToken string) (*Session, error) {
	var s Session
	var expiresAt, lastUsedAt db.Time
	var collectionID sql.NullString
	err := database.QueryRowContext(ctx,
		`SELECT s.id, s.kind, s.access, s.collection_id, s.expires_at, s.last_used_at, u.id, u.email, u.name
		 FROM sessions s JOIN users u ON u.id = s.user_id
		 WHERE s.access_token_hash = $1`, HashToken(rawToken)).
		Scan(&s.ID, &s.Kind, &s.Access, &collectionID, &expiresAt, &lastUsedAt, &s.User.ID, &s.User.Email, &s.User.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoSession
	}
	if err != nil {
		return nil, err
	}
	s.CollectionID = collectionID.String
	now := time.Now()
	if !expiresAt.After(now) {
		if _, err := database.ExecContext(ctx, `DELETE FROM sessions WHERE id = $1`, s.ID); err != nil {
			return nil, err
		}
		return nil, ErrNoSession
	}
	if now.Sub(lastUsedAt.Time) >= touchInterval {
		// The guard on last_used_at lets only one of several concurrent
		// requests write.
		query := `UPDATE sessions SET last_used_at = $2 WHERE id = $1 AND last_used_at <= $3`
		args := []any{s.ID, db.Timestamp(now), db.Timestamp(now.Add(-touchInterval))}
		if s.Kind == KindAgent {
			query = `UPDATE sessions SET last_used_at = $2, expires_at = $4 WHERE id = $1 AND last_used_at <= $3`
			args = append(args, db.Timestamp(now.Add(AgentSessionTTL)))
		}
		if _, err := database.ExecContext(ctx, query, args...); err != nil {
			return nil, err
		}
	}
	return &s, nil
}

// SessionLive reports whether sessionID still exists and is unexpired: whether
// a sync event stream it opened may stay open.
func SessionLive(ctx context.Context, database *db.DB, sessionID string) (bool, error) {
	var live bool
	err := database.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sessions WHERE id = $1 AND expires_at > $2)`,
		sessionID, db.Timestamp(time.Now())).Scan(&live)
	return live, err
}

// DeleteSession removes a session row by id. Deleting an already-gone
// session is not an error.
func DeleteSession(ctx context.Context, database *db.DB, sessionID string) error {
	_, err := database.ExecContext(ctx, `DELETE FROM sessions WHERE id = $1`, sessionID)
	return err
}

// CreateSession opens a full device session for the user, with no device
// details, and returns the raw token the client authenticates with.
func CreateSession(ctx context.Context, database *db.DB, userID string) (string, error) {
	token, _, err := LoginSession(ctx, database, userID, NewSession{})
	return token, err
}

// NewSession describes a session to open.
type NewSession struct {
	Kind   Kind
	Access Access
	// CollectionID is the collection an agent session is bound to; deleting
	// it ends the session.
	CollectionID string
	// DeviceName, DeviceID and IP are "" when unknown.
	DeviceName string
	DeviceID   string
	IP         string
	UserAgent  string
}

// InsertSession opens a session for userID in tx and returns its raw token
// and id. Only the token's hash (HashToken) is stored; an agent's token is an
// agent credential, and its authenticated_at is the Unix epoch. A device session lives
// SessionTTL, an agent session AgentSessionTTL past its last use.
func InsertSession(ctx context.Context, tx *db.Tx, userID string, s NewSession) (token, sessionID string, err error) {
	ttl := SessionTTL
	if s.Kind == KindAgent {
		ttl = AgentSessionTTL
	}
	userAgent := s.UserAgent
	if len(userAgent) > maxUserAgent {
		userAgent = userAgent[:maxUserAgent]
	}
	now := time.Now()
	token, sessionID = GenerateToken(), uuid.NewV7().String()
	authenticatedAt := now
	if s.Kind == KindAgent {
		// No one signed in: an agent session never counts as a recent
		// sign-in (hosted account deletion needs one), whatever code reads it.
		token, authenticatedAt = GenerateAgentToken(), time.Unix(0, 0)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO sessions
		(id, user_id, access_token_hash, expires_at, kind, access, device_name, device_id, created_at, last_used_at, ip, user_agent, authenticated_at, collection_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9, $10, $11, $12, $13)`,
		sessionID, userID, HashToken(token), db.Timestamp(now.Add(ttl)), string(s.Kind), string(s.Access),
		nullable(s.DeviceName), nullable(s.DeviceID), db.Timestamp(now), nullable(s.IP), userAgent, db.Timestamp(authenticatedAt),
		nullable(s.CollectionID))
	if err != nil {
		return "", "", err
	}
	return token, sessionID, nil
}

// LoginSession opens a full device session for userID and returns its raw
// token. When the device gives an id, the user's other device sessions with
// that id are deleted, so each device holds one session; their ids are
// returned so their streams can be ended.
func LoginSession(ctx context.Context, database *db.DB, userID string, s NewSession) (token string, replaced []string, err error) {
	// Read committed whatever the database's default: each statement after
	// the lock below must see what the login before it committed, which a
	// repeatable read snapshot taken at the lock does not. SQLite ignores the
	// level; its writers are serialized anyway.
	tx, err := database.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return "", nil, err
	}
	defer tx.Discard()
	s.Kind, s.Access = KindDevice, AccessFull
	if s.DeviceID != "" {
		// Concurrent logins of one device take turns, so each one's delete
		// sees the session the one before it committed: without the lock two
		// overlapping logins would each miss the other's and both stay.
		if err := database.Dialect().LockMutation(ctx, tx, "device login "+userID+" "+s.DeviceID); err != nil {
			return "", nil, err
		}
	}
	token, sessionID, err := InsertSession(ctx, tx, userID, s)
	if err != nil {
		return "", nil, err
	}
	if s.DeviceID != "" {
		if replaced, err = deleteOtherDeviceSessions(ctx, tx, userID, s.DeviceID, sessionID); err != nil {
			return "", nil, err
		}
	}
	return token, replaced, tx.Commit()
}

// deleteOtherDeviceSessions deletes userID's device sessions with deviceID
// other than keep, and returns their ids.
func deleteOtherDeviceSessions(ctx context.Context, tx *db.Tx, userID, deviceID, keep string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `DELETE FROM sessions
		WHERE user_id = $1 AND kind = 'device' AND device_id = $2 AND id <> $3
		RETURNING id`, userID, deviceID, keep)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var deleted []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		deleted = append(deleted, id)
	}
	return deleted, rows.Err()
}

// SessionInfo is one of a user's sessions as the device list shows it.
type SessionInfo struct {
	ID         string    `json:"id"`
	Kind       Kind      `json:"kind"`
	Access     Access    `json:"access"`
	DeviceName *string   `json:"device_name"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	IP         *string   `json:"ip"`
	UserAgent  string    `json:"user_agent"`
	Current    bool      `json:"current"`
}

const sessionInfoColumns = `id, kind, access, device_name, created_at, last_used_at, expires_at, ip, user_agent`

func scanSessionInfo(row db.Scanner) (SessionInfo, error) {
	var s SessionInfo
	var deviceName, ip sql.NullString
	var createdAt, lastUsedAt, expiresAt db.Time
	if err := row.Scan(&s.ID, &s.Kind, &s.Access, &deviceName, &createdAt, &lastUsedAt, &expiresAt, &ip, &s.UserAgent); err != nil {
		return SessionInfo{}, err
	}
	if deviceName.Valid {
		s.DeviceName = &deviceName.String
	}
	if ip.Valid {
		s.IP = &ip.String
	}
	s.CreatedAt, s.LastUsedAt, s.ExpiresAt = createdAt.Time, lastUsedAt.Time, expiresAt.Time
	return s, nil
}

// ListSessions returns the user's live sessions, most recently used first.
// An empty result is a non-nil slice so it serializes as [].
func ListSessions(ctx context.Context, database *db.DB, userID string) ([]SessionInfo, error) {
	rows, err := database.QueryContext(ctx, `SELECT `+sessionInfoColumns+` FROM sessions
		WHERE user_id = $1 AND expires_at > $2
		ORDER BY last_used_at DESC, id DESC`, userID, db.Timestamp(time.Now()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sessions := []SessionInfo{}
	for rows.Next() {
		s, err := scanSessionInfo(rows)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, s)
	}
	return sessions, rows.Err()
}

// GetSession returns the user's live session sessionID, in either hex case,
// or ErrNoSession.
func GetSession(ctx context.Context, database *db.DB, userID, sessionID string) (SessionInfo, error) {
	if !ids.IsUUID(sessionID) {
		return SessionInfo{}, ErrNoSession
	}
	// Ids are stored in lower case, which SQLite compares exactly.
	sessionID = strings.ToLower(sessionID)
	s, err := scanSessionInfo(database.QueryRowContext(ctx, `SELECT `+sessionInfoColumns+` FROM sessions
		WHERE id = $1 AND user_id = $2 AND expires_at > $3`, sessionID, userID, db.Timestamp(time.Now())))
	if errors.Is(err, sql.ErrNoRows) {
		return SessionInfo{}, ErrNoSession
	}
	return s, err
}

// DeleteUserSession removes the user's session sessionID, in either hex
// case, or returns ErrNoSession when the user has none by that id.
func DeleteUserSession(ctx context.Context, database *db.DB, userID, sessionID string) error {
	if !ids.IsUUID(sessionID) {
		return ErrNoSession
	}
	sessionID = strings.ToLower(sessionID)
	result, err := database.ExecContext(ctx, `DELETE FROM sessions WHERE id = $1 AND user_id = $2`, sessionID, userID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNoSession
	}
	return nil
}

// nullable maps "" to SQL NULL.
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
