package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// DBSnapshotRecord is one row of db_snapshots: an opt-in backup of a
// database container's volume, taken just before an update in its stack
// (docs/containers.md "Database snapshots"). It is a safety net for a
// manual restore, never an input to an automatic database rollback — see
// internal/backup.
type DBSnapshotRecord struct {
	ID     int64
	Stack  string
	Volume string
	// SourceContainer is the database container's *name*, not its ID:
	// the ID changes every time that container is itself updated or
	// rolled back, the name does not.
	SourceContainer string
	FilePath        string
	SizeBytes       int64
	ChecksumSHA256  string
	// AppContainer/AppImageDigest identify the application container whose
	// update triggered this snapshot and the image ID it was running at
	// that moment — the image this snapshot's data is known consistent
	// with (GitHub issue #24). An image ID, never a tag, for the same
	// reason internal/updater records previous_image as one.
	AppContainer   string
	AppImageDigest string
	Status         string // "created" or "failed"
	Error          string
	CreatedAt      time.Time
}

const dbSnapshotColumns = `id, stack, volume, source_container, file_path, size_bytes, checksum_sha256,
	app_container, app_image_digest, status, error, created_at`

// CreateDBSnapshot records a snapshot attempt (successful or failed).
// Retention is a separate step (PruneDBSnapshots) so the caller can
// delete pruned files only after their rows are gone — a crash in
// between leaves at worst an orphaned file, never a row pointing at a
// file that no longer exists.
func (s *Store) CreateDBSnapshot(ctx context.Context, rec DBSnapshotRecord) (int64, error) {
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	res, err := s.db.ExecContext(ctx, `
INSERT INTO db_snapshots
  (stack, volume, source_container, file_path, size_bytes, checksum_sha256, app_container, app_image_digest, status, error, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.Stack, rec.Volume, rec.SourceContainer, rec.FilePath, rec.SizeBytes, rec.ChecksumSHA256,
		rec.AppContainer, rec.AppImageDigest, rec.Status, rec.Error, rec.CreatedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return 0, fmt.Errorf("create db snapshot: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("create db snapshot: %w", err)
	}
	return id, nil
}

// PruneDBSnapshots deletes every "created" snapshot row for stack beyond
// the newest keep, in one transaction, and returns the file paths those
// rows pointed at so the caller can remove the files next. Failed
// attempts are never counted against retention nor pruned: they hold no
// file, and dropping the record of a failure would hide it.
func (s *Store) PruneDBSnapshots(ctx context.Context, stack string, keep int) ([]string, error) {
	if keep <= 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("prune db snapshots: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit

	rows, err := tx.QueryContext(ctx, `
SELECT id, file_path FROM db_snapshots
WHERE stack = ? AND status = 'created'
ORDER BY created_at DESC
LIMIT -1 OFFSET ?`, stack, keep)
	if err != nil {
		return nil, fmt.Errorf("list prunable db snapshots: %w", err)
	}
	var ids []int64
	var paths []string
	for rows.Next() {
		var id int64
		var p string
		if err := rows.Scan(&id, &p); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan prunable db snapshot: %w", err)
		}
		ids = append(ids, id)
		paths = append(paths, p)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("list prunable db snapshots: %w", err)
	}
	_ = rows.Close()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM db_snapshots WHERE id = ?`, id); err != nil {
			return nil, fmt.Errorf("prune db snapshot %d: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("prune db snapshots: %w", err)
	}
	return paths, nil
}

// ListDBSnapshots returns every snapshot attempt for stack, newest first;
// an empty stack lists all stacks.
func (s *Store) ListDBSnapshots(ctx context.Context, stack string) ([]DBSnapshotRecord, error) {
	q := `SELECT ` + dbSnapshotColumns + ` FROM db_snapshots`
	var args []any
	if stack != "" {
		q += ` WHERE stack = ?`
		args = append(args, stack)
	}
	q += ` ORDER BY created_at DESC, id DESC`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list db snapshots: %w", err)
	}
	defer rows.Close() //nolint:errcheck // no actionable recovery from this error

	var out []DBSnapshotRecord
	for rows.Next() {
		rec, err := scanDBSnapshot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// GetDBSnapshot returns one snapshot by id, or ok=false if none exists.
func (s *Store) GetDBSnapshot(ctx context.Context, id int64) (DBSnapshotRecord, bool, error) {
	rec, err := scanDBSnapshot(s.db.QueryRowContext(ctx,
		`SELECT `+dbSnapshotColumns+` FROM db_snapshots WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return DBSnapshotRecord{}, false, nil
	}
	if err != nil {
		return DBSnapshotRecord{}, false, fmt.Errorf("get db snapshot %d: %w", id, err)
	}
	return rec, true, nil
}

// LatestDBSnapshot returns the most recent successful snapshot for stack —
// what the Containers page offers to restore next to Rollback.
func (s *Store) LatestDBSnapshot(ctx context.Context, stack string) (DBSnapshotRecord, bool, error) {
	rec, err := scanDBSnapshot(s.db.QueryRowContext(ctx,
		`SELECT `+dbSnapshotColumns+` FROM db_snapshots WHERE stack = ? AND status = 'created'
		 ORDER BY created_at DESC, id DESC LIMIT 1`, stack))
	if errors.Is(err, sql.ErrNoRows) {
		return DBSnapshotRecord{}, false, nil
	}
	if err != nil {
		return DBSnapshotRecord{}, false, fmt.Errorf("latest db snapshot for %s: %w", stack, err)
	}
	return rec, true, nil
}

func scanDBSnapshot(row interface{ Scan(...any) error }) (DBSnapshotRecord, error) {
	var rec DBSnapshotRecord
	var createdAt string
	if err := row.Scan(&rec.ID, &rec.Stack, &rec.Volume, &rec.SourceContainer, &rec.FilePath, &rec.SizeBytes,
		&rec.ChecksumSHA256, &rec.AppContainer, &rec.AppImageDigest, &rec.Status, &rec.Error, &createdAt); err != nil {
		return DBSnapshotRecord{}, err
	}
	t, err := time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return DBSnapshotRecord{}, fmt.Errorf("parse db snapshot timestamp: %w", err)
	}
	rec.CreatedAt = t
	return rec, nil
}

// --- Settings: retention -----------------------------------------------

const dbSnapshotRetentionKey = "backups.retention_count"

// Database-snapshot retention bounds (docs/settings.md).
const (
	DefaultDBSnapshotRetention = 5
	MinDBSnapshotRetention     = 1
	MaxDBSnapshotRetention     = 100
)

// GetDBSnapshotRetention returns how many successful snapshots are kept
// per stack, or DefaultDBSnapshotRetention if unset or out of range.
func (s *Store) GetDBSnapshotRetention(ctx context.Context) (int, error) {
	raw, ok, err := s.GetSetting(ctx, dbSnapshotRetentionKey)
	if err != nil {
		return DefaultDBSnapshotRetention, err
	}
	if !ok {
		return DefaultDBSnapshotRetention, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < MinDBSnapshotRetention || n > MaxDBSnapshotRetention {
		return DefaultDBSnapshotRetention, nil
	}
	return n, nil
}

// SetDBSnapshotRetention updates the per-stack retention count. Callers
// validate against [MinDBSnapshotRetention, MaxDBSnapshotRetention] first.
func (s *Store) SetDBSnapshotRetention(ctx context.Context, n int) error {
	return s.SetSetting(ctx, dbSnapshotRetentionKey, strconv.Itoa(n))
}

// LatestDBSnapshotForApp returns the most recent successful snapshot taken
// before an update of appContainer — what the Containers page offers to
// restore on that container's row, next to Rollback.
func (s *Store) LatestDBSnapshotForApp(ctx context.Context, appContainer string) (DBSnapshotRecord, bool, error) {
	rec, err := scanDBSnapshot(s.db.QueryRowContext(ctx,
		`SELECT `+dbSnapshotColumns+` FROM db_snapshots WHERE app_container = ? AND status = 'created'
		 ORDER BY created_at DESC, id DESC LIMIT 1`, appContainer))
	if errors.Is(err, sql.ErrNoRows) {
		return DBSnapshotRecord{}, false, nil
	}
	if err != nil {
		return DBSnapshotRecord{}, false, fmt.Errorf("latest db snapshot for %s: %w", appContainer, err)
	}
	return rec, true, nil
}
