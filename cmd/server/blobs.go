package main

import (
	"errors"
	"io"
	"net/http"
	"os"
	"slices"

	"github.com/rs/zerolog/hlog"

	"futo-notes-server/internal/auth"
	"futo-notes-server/internal/blobframe"
	"futo-notes-server/internal/blobs"
	"futo-notes-server/internal/db"
	"futo-notes-server/internal/httputil"
	"futo-notes-server/internal/ids"
	"futo-notes-server/internal/objects"
	"futo-notes-server/internal/syncapi"
)

type uploadBlobResponse struct {
	Key string `json:"key"`
}

func handleUploadBlob(database *db.DB, store *blobs.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, ok := readBlobBody(w, r)
		if !ok {
			return
		}

		key, err := stageBlob(r, database, store, body)
		if err != nil {
			syncapi.ServerError(w, r, "staging blob", err)
			return
		}
		syncapi.WriteJSON(w, http.StatusCreated, uploadBlobResponse{Key: key})
	}
}

// stageBlob stages data for the request's session: an agent's blob is
// recorded with its collection, so only that collection's agents, or a full
// session, may claim or delete it.
func stageBlob(r *http.Request, database *db.DB, store *blobs.Store, data []byte) (string, error) {
	session := syncapi.SessionFrom(r)
	if session.Kind == auth.KindAgent {
		return blobs.StageIn(r.Context(), database, store, session.User.ID, session.CollectionID, data)
	}
	return blobs.Stage(r.Context(), database, store, session.User.ID, data)
}

// stagedBlob is the staged blob key as the request's session may claim it: an
// agent only one staged for its collection.
func stagedBlob(r *http.Request, key string) objects.Blob {
	if session := syncapi.SessionFrom(r); session.Kind == auth.KindAgent {
		return objects.CollectionStagedBlob(key, session.CollectionID)
	}
	return objects.StagedBlob(key)
}

// blobKeyFrom rebuilds the storage key from the path. A key naming another
// user, or a malformed one, is reported as absent rather than forbidden.
func blobKeyFrom(r *http.Request) (string, bool) {
	userID := syncapi.SessionFrom(r).User.ID
	key := r.PathValue("userId") + "/" + r.PathValue("blobId")
	return key, ids.IsOwnBlobKey(userID, key)
}

// reachesBlob reports whether session may read its user's blob key: a device
// session any of them, an agent session those of its collection.
func reachesBlob(r *http.Request, database *db.DB, session *auth.Session, key string) (bool, error) {
	if session.Kind != auth.KindAgent {
		return true, nil
	}
	return blobs.InCollection(r.Context(), database, key, session.CollectionID)
}

func handleDownloadBlob(database *db.DB, store *blobs.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, ok := blobKeyFrom(r)
		if ok {
			var err error
			if ok, err = reachesBlob(r, database, syncapi.SessionFrom(r), key); err != nil {
				syncapi.ServerError(w, r, "checking a blob's collection", err)
				return
			}
		}
		if !ok {
			syncapi.WriteError(w, http.StatusNotFound, "not found")
			return
		}
		// Disk is what the client can actually read: the ledger state decides
		// when bytes may be reclaimed, not whether an owner may fetch them.
		file, err := store.Open(key)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				syncapi.WriteError(w, http.StatusNotFound, "not found")
				return
			}
			syncapi.ServerError(w, r, "opening blob", err)
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			syncapi.ServerError(w, r, "stating blob", err)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "", info.ModTime(), file)
	}
}

func handleDeleteBlob(database *db.DB, store *blobs.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, ok := blobKeyFrom(r)
		if !ok {
			syncapi.WriteError(w, http.StatusNotFound, "not found")
			return
		}
		session := syncapi.SessionFrom(r)
		var deleted bool
		var err error
		if session.Kind == auth.KindAgent {
			deleted, err = blobs.DeleteIn(r.Context(), database, store, session.User.ID, session.CollectionID, key)
		} else {
			deleted, err = blobs.Delete(r.Context(), database, store, session.User.ID, key)
		}
		if errors.Is(err, blobs.ErrNotFound) {
			syncapi.WriteError(w, http.StatusNotFound, "not found")
			return
		}
		if err != nil {
			syncapi.ServerError(w, r, "deleting blob", err)
			return
		}
		if !deleted {
			syncapi.WriteError(w, http.StatusConflict, "blob is in use")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleBatchFetchBlobs(database *db.DB, store *blobs.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, ok := syncapi.ReadLimitedBody(w, r, blobframe.MaxRequestBytes, "request too large")
		if !ok {
			return
		}
		keys, err := blobframe.ParseRequest(body)
		if err != nil {
			syncapi.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		session := syncapi.SessionFrom(r)
		var hidden map[string]bool
		if session.Kind == auth.KindAgent {
			// Malformed and other users' keys are missing frames already, and
			// go nowhere near the database.
			var own []string
			for _, key := range keys {
				if ids.IsOwnBlobKey(session.User.ID, key) && !slices.Contains(own, key) {
					own = append(own, key)
				}
			}
			in, err := blobs.InCollectionKeys(r.Context(), database, own, session.CollectionID)
			if err != nil {
				syncapi.ServerError(w, r, "checking blobs' collection", err)
				return
			}
			hidden = map[string]bool{}
			for _, key := range own {
				hidden[key] = !in[key]
			}
		}

		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		if err := streamBlobBatch(w, store, session.User.ID, keys, hidden); err != nil {
			hlog.FromRequest(r).Error().Err(err).Str("method", r.Method).Str("path", httputil.LogPath(r)).Msg("streaming blob batch")
			// The status line is already out, so there is no error frame to
			// send. Drop the connection and let the client retry a transfer it
			// sees as truncated.
			panic(http.ErrAbortHandler)
		}
	}
}

// streamBlobBatch writes one frame per key, in request order. A hidden key is
// missing, as another user's is.
func streamBlobBatch(w io.Writer, store *blobs.Store, userID string, keys []string, hidden map[string]bool) error {
	enc := blobframe.NewEncoder(w, blobframe.MaxBatchBytes)
	for _, key := range keys {
		if err := writeBlobFrame(enc, store, userID, key, hidden[key]); err != nil {
			return err
		}
	}
	return nil
}

func writeBlobFrame(enc *blobframe.Encoder, store *blobs.Store, userID, key string, hidden bool) error {
	if hidden || !ids.IsOwnBlobKey(userID, key) {
		return enc.Missing(key)
	}
	file, err := store.Open(key)
	if errors.Is(err, os.ErrNotExist) {
		return enc.Missing(key)
	}
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	_, err = enc.Blob(key, info.Size(), file)
	return err
}
