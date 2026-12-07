package api

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/arnaudcharles/doupro/internal/auth"
	"github.com/arnaudcharles/doupro/internal/events"
	"github.com/arnaudcharles/doupro/internal/store"
	"github.com/arnaudcharles/doupro/internal/updater"
)

// dbSnapshotResponse is the API shape of store.DBSnapshotRecord. The file
// path is deliberately not exposed.
type dbSnapshotResponse struct {
	ID              int64  `json:"id"`
	Stack           string `json:"stack"`
	Volume          string `json:"volume"`
	SourceContainer string `json:"source_container"`
	SizeBytes       int64  `json:"size_bytes"`
	ChecksumSHA256  string `json:"checksum_sha256"`
	AppContainer    string `json:"app_container"`
	AppImageDigest  string `json:"app_image_digest"`
	Status          string `json:"status"`
	Error           string `json:"error,omitempty"`
	CreatedAt       string `json:"created_at"`
}

// handleListDBSnapshots backs GET /api/v1/backups?stack=.
func handleListDBSnapshots(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		recs, err := st.ListDBSnapshots(r.Context(), r.URL.Query().Get("stack"))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to list database snapshots")
			return
		}
		out := make([]dbSnapshotResponse, 0, len(recs))
		for _, rec := range recs {
			out = append(out, dbSnapshotResponse{
				ID: rec.ID, Stack: rec.Stack, Volume: rec.Volume, SourceContainer: rec.SourceContainer,
				SizeBytes: rec.SizeBytes, ChecksumSHA256: rec.ChecksumSHA256, AppContainer: rec.AppContainer,
				AppImageDigest: rec.AppImageDigest, Status: rec.Status, Error: rec.Error,
				CreatedAt: rec.CreatedAt.Format(time.RFC3339),
			})
		}
		writeJSON(w, http.StatusOK, out)
	}
}

// handleRestoreDBSnapshot backs POST /api/v1/backups/{id}/restore: an
// explicit restore of its own, never triggered by a rollback. Like the
// update and rollback actions, a plain HTML form post is redirected back
// to the Containers page.
func handleRestoreDBSnapshot(upd *updater.Updater) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || id <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_id", "invalid snapshot id")
			return
		}
		opCtx, cancel := operationContext(r.Context())
		defer cancel()
		err = upd.RestoreDBSnapshot(opCtx, id, events.ActorUser, auth.ActorFromContext(r.Context()))
		if errors.Is(err, updater.ErrSnapshotNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "database snapshot not found")
			return
		}
		respondAction(w, r, err, "restore_failed")
	}
}
