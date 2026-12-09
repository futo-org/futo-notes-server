// Package blobs owns the blob_ledger table and on-disk blob storage.
package blobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"uuid"

	"futo-notes-server/internal/db"
)

// Store writes blobs under Dir using the storage key as a relative path,
// so a key like {userId}/{blobId} becomes a subdirectory plus file. This
// matches the layout the TypeScript server's FsBlobStore left on disk.
type Store struct {
	Dir string
}

// path returns the file that holds key.
func (s *Store) path(key string) string {
	return filepath.Join(s.Dir, filepath.FromSlash(key))
}

// Put writes data under key, creating its directory as needed.
func (s *Store) Put(key string, data []byte) error {
	full := s.path(key)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	return os.WriteFile(full, data, 0o644)
}

// Stage mints a storage key scoped to the user, records it in blob_ledger as
// staged, and writes the bytes. The ledger row goes first: if the file write
// fails, the row is a staged entry with no bytes behind it, and garbage
// collection removes it after 24 hours.
func Stage(ctx context.Context, database *db.DB, store *Store, userID string, data []byte) (string, error) {
	return StageIn(ctx, database, store, userID, "", data)
}

// StageIn is Stage for an agent session bound to collectionID: the staged
// row records the collection, and only that collection's agents, or a full
// session, may claim or delete it. "" stages for a full session.
func StageIn(ctx context.Context, database *db.DB, store *Store, userID, collectionID string, data []byte) (string, error) {
	key := userID + "/" + uuid.NewV7().String()
	var collection any
	if collectionID != "" {
		collection = collectionID
	}
	if _, err := database.ExecContext(ctx,
		`INSERT INTO blob_ledger (blob_key, user_id, size_bytes, state, collection_id, created_at, state_changed_at)
		 VALUES ($1, $2, $3, 'staged', $4, $5, $5)`, key, userID, len(data), collection, db.Timestamp(time.Now())); err != nil {
		return "", err
	}
	if err := store.Put(key, data); err != nil {
		return "", err
	}
	return key, nil
}

// Open opens the blob stored under key for reading.
func (s *Store) Open(key string) (*os.File, error) {
	return os.Open(s.path(key))
}

// Exists reports whether a blob file is stored under key.
func (s *Store) Exists(key string) (bool, error) {
	_, err := os.Stat(s.path(key))
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, err
	}
}

// Remove reports success when the file is already gone, so callers can treat
// deletion as idempotent.
func (s *Store) Remove(key string) error {
	err := os.Remove(s.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Delete removes a blob that is still staged, along with its ledger row. It
// reports false when the ledger holds the key in any other state, whoever the
// row names as owner: those are owned by object and collection lifetime, not
// by the client. A key with no
// ledger row is a legacy or reconciled file and is deleted outright. A key
// outside the caller's namespace is refused before any file is touched.
//
// The row goes first. If the file removal then fails, storage reconciliation
// re-adopts the file as staged and garbage collection purges it later.
func Delete(ctx context.Context, database *db.DB, store *Store, userID, key string) (bool, error) {
	return deleteStaged(ctx, database, store, userID, key, nil)
}

// ErrNotFound reports that an agent asked to delete a key it may not touch:
// one with no staged row of its collection, untracked files included.
var ErrNotFound = errors.New("blob not found")

// DeleteIn is Delete for an agent session bound to collectionID: it deletes
// only a blob staged for that collection and returns ErrNotFound for any
// other key, before touching it.
func DeleteIn(ctx context.Context, database *db.DB, store *Store, userID, collectionID, key string) (bool, error) {
	return deleteStaged(ctx, database, store, userID, key, &collectionID)
}

// deleteStaged is Delete, limited to collection's staged blobs when
// collection is not nil.
func deleteStaged(ctx context.Context, database *db.DB, store *Store, userID, key string, collection *string) (bool, error) {
	if !strings.HasPrefix(key, userID+"/") {
		return false, nil
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Discard()

	// Keyed on blob_key alone. The namespace prefix already establishes who
	// owns the key, and a row recorded against a different user_id — which
	// migration 010 can produce for a legacy_shared key — has to block the
	// delete rather than read as absent.
	var state string
	var stagedFor sql.NullString
	err = tx.QueryRowContext(ctx,
		`SELECT state, collection_id FROM blob_ledger WHERE blob_key = $1`+database.Dialect().ForUpdate(), key).Scan(&state, &stagedFor)
	switch {
	case collection != nil && (err != nil || !stagedFor.Valid || !strings.EqualFold(stagedFor.String, *collection)):
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		return false, ErrNotFound
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return false, err
	case state != "staged":
		return false, nil
	default:
		if _, err := tx.ExecContext(ctx, `DELETE FROM blob_ledger WHERE blob_key = $1`, key); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, store.Remove(key)
}

// InCollection reports whether the blob key belongs to collection
// collectionID (see InCollectionKeys).
func InCollection(ctx context.Context, database *db.DB, key, collectionID string) (bool, error) {
	in, err := InCollectionKeys(ctx, database, []string{key}, collectionID)
	return in[key], err
}

// InCollectionKeys returns which of keys belong to collection collectionID,
// in one query: a key's ledger row names that collection, or the blob is a
// legacy one several objects share and one of them is in it. Pass only
// well-formed keys (ids.IsOwnBlobKey); the database may refuse others.
func InCollectionKeys(ctx context.Context, database *db.DB, keys []string, collectionID string) (map[string]bool, error) {
	in := map[string]bool{}
	if len(keys) == 0 {
		return in, nil
	}
	args := []any{collectionID}
	placeholders := make([]string, 0, len(keys))
	for _, key := range keys {
		args = append(args, key)
		placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)))
	}
	rows, err := database.QueryContext(ctx, `SELECT l.blob_key FROM blob_ledger l
		WHERE l.blob_key IN (`+strings.Join(placeholders, ", ")+`) AND (l.collection_id = $1 OR l.state = 'legacy_shared'
			AND EXISTS (SELECT 1 FROM objects o WHERE o.collection_id = $1 AND o.blob_key = l.blob_key))`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		in[key] = true
	}
	return in, rows.Err()
}
