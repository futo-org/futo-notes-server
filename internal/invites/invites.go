// Package invites owns the invites table: one-time invites that pair an agent
// with a user's vault, without a password.
package invites

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"strings"
	"time"
	"uuid"

	"futo-notes-server/internal/auth"
	"futo-notes-server/internal/db"
	"futo-notes-server/internal/ids"
)

const (
	// TTL is how long an invite can be redeemed after it is created.
	TTL = 30 * time.Minute
	// MaxPending is how many pending invites a user may hold at once.
	MaxPending = 10
	// MaxSealedKey caps the sealed vault key, in bytes.
	MaxSealedKey = 1024
)

var (
	// ErrNotFound reports that the invite does not exist or belongs to
	// another user. The two cases are deliberately indistinguishable.
	ErrNotFound = errors.New("invite not found")
	// ErrInvalid reports that a token names no pending invite: unknown,
	// used, cancelled and expired are deliberately indistinguishable.
	ErrInvalid = errors.New("invite is not valid")
	// ErrTooMany reports that the user already holds MaxPending pending
	// invites.
	ErrTooMany = errors.New("too many pending invites")
	// ErrCollectionNotFound reports that the collection does not exist or
	// belongs to another user.
	ErrCollectionNotFound = errors.New("collection not found")
	// ErrNoVaultKey reports that the collection has no vault key material
	// yet, so an agent could not open it.
	ErrNoVaultKey = errors.New("collection has no vault key")
)

// Status is where an invite is in its life.
type Status string

// The invite statuses. Only a pending invite can be redeemed or cancelled.
const (
	StatusPending   Status = "pending"
	StatusUsed      Status = "used"
	StatusCancelled Status = "cancelled"
	StatusExpired   Status = "expired"
)

// Invite is one of a user's invites.
type Invite struct {
	ID          string
	Access      auth.Access
	CreatedAt   time.Time
	ExpiresAt   time.Time
	UsedAt      *time.Time
	CancelledAt *time.Time
	// SessionID is the session the invite created, while it exists.
	SessionID *string
}

// Status returns the invite's status at now.
func (i Invite) Status(now time.Time) Status {
	switch {
	case i.UsedAt != nil:
		return StatusUsed
	case i.CancelledAt != nil:
		return StatusCancelled
	case !i.ExpiresAt.After(now):
		return StatusExpired
	}
	return StatusPending
}

// ValidToken reports whether token has the shape of an invite token: 32
// bytes, base64url without padding.
func ValidToken(token string) bool {
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(token)
	return len(token) == 43 && err == nil && len(decoded) == 32
}

const selectColumns = `id, access, created_at, expires_at, used_at, cancelled_at, session_id`

func scanInvite(row db.Scanner) (Invite, error) {
	var i Invite
	var createdAt, expiresAt db.Time
	var usedAt, cancelledAt sql.Null[db.Time]
	var sessionID sql.NullString
	if err := row.Scan(&i.ID, &i.Access, &createdAt, &expiresAt, &usedAt, &cancelledAt, &sessionID); err != nil {
		return Invite{}, err
	}
	i.CreatedAt, i.ExpiresAt = createdAt.Time, expiresAt.Time
	i.UsedAt, i.CancelledAt = timePtr(usedAt), timePtr(cancelledAt)
	if sessionID.Valid {
		i.SessionID = &sessionID.String
	}
	return i, nil
}

// Create stores a pending invite to userID's collection collectionID, which
// must already hold vault key material. Only the SHA-256 of token is stored.
// It returns ErrCollectionNotFound unless the user owns the collection,
// ErrNoVaultKey before its key is set, and ErrTooMany when the user already
// holds MaxPending pending invites. It never creates a collection.
func Create(ctx context.Context, database *db.DB, userID, collectionID, token string, access auth.Access, sealedKey string) (Invite, error) {
	if !ids.IsUUID(collectionID) {
		return Invite{}, ErrCollectionNotFound
	}
	// Ids are stored in lower case, which SQLite compares exactly.
	collectionID = strings.ToLower(collectionID)
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return Invite{}, err
	}
	defer tx.Discard()
	// The user row lock serializes a user's concurrent creates, so the
	// pending count cannot be overrun.
	var lockedID string
	if err := tx.QueryRowContext(ctx,
		`SELECT id FROM users WHERE id = $1`+database.Dialect().ForUpdate(), userID).Scan(&lockedID); err != nil {
		return Invite{}, err
	}
	var keyUpdatedAt sql.Null[db.Time]
	err = tx.QueryRowContext(ctx, `SELECT key_updated_at FROM collections WHERE id = $1 AND user_id = $2`,
		collectionID, userID).Scan(&keyUpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Invite{}, ErrCollectionNotFound
	}
	if err != nil {
		return Invite{}, err
	}
	if !keyUpdatedAt.Valid {
		return Invite{}, ErrNoVaultKey
	}
	now := time.Now()
	var pending int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM invites
		WHERE user_id = $1 AND used_at IS NULL AND cancelled_at IS NULL AND expires_at > $2`,
		userID, db.Timestamp(now)).Scan(&pending); err != nil {
		return Invite{}, err
	}
	if pending >= MaxPending {
		return Invite{}, ErrTooMany
	}
	invite, err := scanInvite(tx.QueryRowContext(ctx, `INSERT INTO invites
		(id, user_id, collection_id, token_hash, access, sealed_key, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING `+selectColumns,
		uuid.NewV7().String(), userID, collectionID, auth.HashToken(token), string(access), sealedKey,
		db.Timestamp(now), db.Timestamp(now.Add(TTL))))
	if err != nil {
		return Invite{}, err
	}
	return invite, tx.Commit()
}

// Pending returns the user's pending invites, newest first. An empty result
// is a non-nil slice so it serializes as [].
func Pending(ctx context.Context, database *db.DB, userID string) ([]Invite, error) {
	rows, err := database.QueryContext(ctx, `SELECT `+selectColumns+` FROM invites
		WHERE user_id = $1 AND used_at IS NULL AND cancelled_at IS NULL AND expires_at > $2
		ORDER BY created_at DESC, id DESC`, userID, db.Timestamp(time.Now()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	invites := []Invite{}
	for rows.Next() {
		i, err := scanInvite(rows)
		if err != nil {
			return nil, err
		}
		invites = append(invites, i)
	}
	return invites, rows.Err()
}

// Get returns the user's invite id, in either hex case and any status, or
// ErrNotFound.
func Get(ctx context.Context, database *db.DB, userID, id string) (Invite, error) {
	if !ids.IsUUID(id) {
		return Invite{}, ErrNotFound
	}
	// Ids are stored in lower case, which SQLite compares exactly.
	id = strings.ToLower(id)
	i, err := scanInvite(database.QueryRowContext(ctx,
		`SELECT `+selectColumns+` FROM invites WHERE id = $1 AND user_id = $2`, id, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return Invite{}, ErrNotFound
	}
	return i, err
}

// Cancel cancels the user's invite id if it is still pending. Cancelling an
// invite that is already used, cancelled or expired does nothing. It returns
// ErrNotFound when the user has no invite by that id.
func Cancel(ctx context.Context, database *db.DB, userID, id string) error {
	if !ids.IsUUID(id) {
		return ErrNotFound
	}
	id = strings.ToLower(id)
	now := db.Timestamp(time.Now())
	result, err := database.ExecContext(ctx, `UPDATE invites SET cancelled_at = $3
		WHERE id = $1 AND user_id = $2 AND used_at IS NULL AND cancelled_at IS NULL AND expires_at > $3`,
		id, userID, now)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n > 0 {
		return err
	}
	var exists int
	err = database.QueryRowContext(ctx, `SELECT 1 FROM invites WHERE id = $1 AND user_id = $2`, id, userID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// Device is what a redeeming agent tells about itself, and where its request
// came from.
type Device struct {
	Name      string
	IP        string
	UserAgent string
}

// Redeemed is what redeeming an invite gives the agent.
type Redeemed struct {
	Token        string
	User         auth.User
	CollectionID string
	Access       auth.Access
	SealedKey    string
	// StorageRefreshToken is what IssueStorageToken issued; "" without one.
	StorageRefreshToken string
}

// IssueStorageToken issues the storage refresh token of the agent session
// sessionID in the redeem's transaction tx, and returns it raw. Only a server
// whose blobs live in regional storage has one.
type IssueStorageToken func(ctx context.Context, tx *db.Tx, sessionID string) (string, error)

// Redeem uses the pending invite token names, once: it opens an agent session
// with the invite's access, bound to the invite's collection, for device,
// issues its storage refresh token when issue is not nil, and records the
// session on the invite. Of several
// concurrent redeems of one token exactly one succeeds. Any token that names no
// pending invite returns ErrInvalid.
func Redeem(ctx context.Context, database *db.DB, token string, device Device, issue IssueStorageToken) (Redeemed, error) {
	if !ValidToken(token) {
		return Redeemed{}, ErrInvalid
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return Redeemed{}, err
	}
	defer tx.Discard()

	// One conditional UPDATE is the single use: a concurrent redeem waits on
	// the row and then no longer matches it.
	now := db.Timestamp(time.Now())
	var inviteID, userID string
	var r Redeemed
	var expiresAt db.Time
	err = tx.QueryRowContext(ctx, `UPDATE invites SET used_at = $2
		WHERE token_hash = $1 AND used_at IS NULL AND cancelled_at IS NULL AND expires_at > $2
		RETURNING id, user_id, collection_id, access, sealed_key, expires_at`, auth.HashToken(token), now).
		Scan(&inviteID, &userID, &r.CollectionID, &r.Access, &r.SealedKey, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Redeemed{}, ErrInvalid
	}
	if err != nil {
		return Redeemed{}, err
	}
	// now was taken before the row lock, which a concurrent cancel or redeem
	// may have held for a while: the invite must still be live once it is
	// ours.
	if !expiresAt.After(time.Now()) {
		return Redeemed{}, ErrInvalid
	}

	var sessionID string
	r.Token, sessionID, err = auth.InsertSession(ctx, tx, userID, auth.NewSession{
		Kind:         auth.KindAgent,
		Access:       r.Access,
		CollectionID: r.CollectionID,
		DeviceName:   device.Name,
		IP:           device.IP,
		UserAgent:    device.UserAgent,
	})
	if err != nil {
		return Redeemed{}, err
	}
	if issue != nil {
		if r.StorageRefreshToken, err = issue(ctx, tx, sessionID); err != nil {
			return Redeemed{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE invites SET session_id = $2 WHERE id = $1`, inviteID, sessionID); err != nil {
		return Redeemed{}, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT id, email, name FROM users WHERE id = $1`, userID).
		Scan(&r.User.ID, &r.User.Email, &r.User.Name); err != nil {
		return Redeemed{}, err
	}
	return r, tx.Commit()
}

// timePtr returns t's time, or nil when it is NULL.
func timePtr(t sql.Null[db.Time]) *time.Time {
	if !t.Valid {
		return nil
	}
	return &t.V.Time
}
