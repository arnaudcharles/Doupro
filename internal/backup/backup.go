// Package backup implements opt-in database-volume snapshots taken just
// before an update in a stack, and their manual restore (docs/containers.md
// "Database snapshots", GitHub issues #23 and #24).
//
// It is a safety net next to container rollback, never a substitute for it
// and never automatic: DoUpRo cannot know whether a snapshot's schema is
// compatible with whatever application version runs now, so restoring one
// is always a deliberate operator action.
//
// Snapshots are cold: the database container is stopped while its volume
// is read (a file-level copy of a running database is not a reliable
// backup), then started again. The volume is read over the Engine API's
// container-archive endpoint, so taking a snapshot needs no helper
// container. Restoring does need one (RunRestoreHelper): the Engine API can
// add files to a container but not delete them, and a restore that leaves
// files the snapshot did not contain (WAL segments, relations created
// since) produces a corrupt database.
package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/strslice"

	"github.com/arnaudcharles/doupro/internal/docker"
	"github.com/arnaudcharles/doupro/internal/events"
	"github.com/arnaudcharles/doupro/internal/metrics"
	"github.com/arnaudcharles/doupro/internal/store"
)

// LabelBackupVolume is the opt-in label, set on a database container,
// naming the Docker volume (its full name, e.g. Compose's
// "<project>_<volume>") to snapshot before any container in the same stack
// is updated. Never inferred from an image name.
const LabelBackupVolume = "doupro.backup.volume"

const (
	stopTimeout       = 60 * time.Second
	restartTimeout    = 2 * time.Minute
	restartStability  = 5 * time.Second
	restoreTargetPath = "/doupro-restore-target"
	// RestoreHelperCommand is the hidden doupro subcommand the restore
	// helper container runs.
	RestoreHelperCommand = "db-restore-helper"
	// ExitCodeUntouched is the restore helper's exit code when it failed
	// before modifying the target volume, so the database can safely be
	// started again on its untouched data.
	ExitCodeUntouched = 3
)

// Snapshotter takes and restores database-volume snapshots.
type Snapshotter struct {
	docker *docker.Client
	store  *store.Store
	logger *events.Logger
}

// New builds a Snapshotter. docker and st must already be open/connected.
func New(dockerClient *docker.Client, st *store.Store, logger *events.Logger) *Snapshotter {
	return &Snapshotter{docker: dockerClient, store: st, logger: logger}
}

// Target is the database container a stack opted in, and its volume.
type Target struct {
	Container string // container name
	Volume    string
}

// Candidate returns the container in stack carrying LabelBackupVolume, if
// any. Exactly one per stack is supported: several is reported as an error
// rather than silently snapshotting only one of them.
func (s *Snapshotter) Candidate(ctx context.Context, stack string) (Target, bool, error) {
	if stack == "" {
		return Target{}, false, nil
	}
	containers, err := s.docker.List(ctx)
	if err != nil {
		return Target{}, false, fmt.Errorf("list containers for backup candidate: %w", err)
	}
	var found []Target
	for _, c := range containers {
		if c.Stack != stack {
			continue
		}
		if v := strings.TrimSpace(c.Labels[LabelBackupVolume]); v != "" {
			found = append(found, Target{Container: c.Name, Volume: v})
		}
	}
	switch len(found) {
	case 0:
		return Target{}, false, nil
	case 1:
		return found[0], true, nil
	default:
		names := make([]string, 0, len(found))
		for _, t := range found {
			names = append(names, t.Container)
		}
		sort.Strings(names)
		return Target{}, false, fmt.Errorf("stack %s has %d containers labeled %s (%s); only one per stack is supported",
			stack, len(found), LabelBackupVolume, strings.Join(names, ", "))
	}
}

// SnapshotRequest describes one snapshot to take.
type SnapshotRequest struct {
	DataDir      string
	Stack        string
	Target       Target
	AppContainer string // application container whose update triggered this
	AppImageID   string // its image ID before the update
}

// Snapshot takes a cold snapshot of req.Target's volume into
// <DataDir>/backups/<stack>/<timestamp>.tar and records the attempt,
// successful or not, paired with the application image. On success it also
// applies retention. The database is always started again if it was
// running, even when the copy failed.
func (s *Snapshotter) Snapshot(ctx context.Context, req SnapshotRequest) (store.DBSnapshotRecord, error) {
	start := time.Now()
	rec := store.DBSnapshotRecord{
		Stack: req.Stack, Volume: req.Target.Volume, SourceContainer: req.Target.Container,
		AppContainer: req.AppContainer, AppImageDigest: req.AppImageID,
	}
	path, size, checksum, snapErr, restartErr := s.coldArchive(ctx, req)
	rec.FilePath, rec.SizeBytes, rec.ChecksumSHA256 = path, size, checksum
	metrics.DBSnapshotDurationSeconds.WithLabelValues(req.Stack).Observe(time.Since(start).Seconds())
	if restartErr != nil {
		s.logger.Emit(ctx, events.Event{
			Level: events.LevelError, Type: "db_snapshot.restart_failed", Container: req.Target.Container, Actor: events.ActorSystem,
			Message:  fmt.Sprintf("database container %s was stopped for a snapshot and did not come back: %v", req.Target.Container, restartErr),
			Metadata: map[string]any{"stack": req.Stack},
		})
	}
	if snapErr != nil {
		_, err := s.recordFailure(ctx, rec, snapErr)
		return rec, errors.Join(err, restartErr)
	}

	rec.Status = "created"
	id, err := s.store.CreateDBSnapshot(ctx, rec)
	if err != nil {
		_ = os.Remove(path)
		_, err = s.recordFailure(ctx, rec, fmt.Errorf("record snapshot: %w", err))
		return rec, errors.Join(err, restartErr)
	}
	rec.ID = id
	metrics.DBSnapshotsTotal.WithLabelValues(req.Stack, "created").Inc()
	metrics.DBSnapshotBytes.WithLabelValues(req.Stack).Observe(float64(size))
	s.logger.Emit(ctx, events.Event{
		Level: events.LevelInfo, Type: "db_snapshot.created", Container: req.Target.Container, Actor: events.ActorSystem,
		Message: fmt.Sprintf("database snapshot %d of volume %s taken before updating %s (%d bytes, paired with image %s)",
			id, req.Target.Volume, req.AppContainer, size, req.AppImageID),
		Metadata: map[string]any{"snapshot_id": id, "stack": req.Stack, "volume": req.Target.Volume,
			"size_bytes": size, "app_container": req.AppContainer, "app_image_digest": req.AppImageID},
	})

	keep, err := s.store.GetDBSnapshotRetention(ctx)
	if err != nil {
		keep = store.DefaultDBSnapshotRetention
	}
	s.prune(ctx, req.Stack, keep)
	return rec, restartErr
}

// RecordSkipped records a snapshot that was due but not attempted (for
// example because the database container was busy with another
// operation), so the gap is visible in the Logs page and the API.
func (s *Snapshotter) RecordSkipped(ctx context.Context, req SnapshotRequest, reason error) {
	_, _ = s.recordFailure(ctx, store.DBSnapshotRecord{
		Stack: req.Stack, Volume: req.Target.Volume, SourceContainer: req.Target.Container,
		AppContainer: req.AppContainer, AppImageDigest: req.AppImageID,
	}, reason)
}

func (s *Snapshotter) recordFailure(ctx context.Context, rec store.DBSnapshotRecord, cause error) (store.DBSnapshotRecord, error) {
	rec.Status = "failed"
	rec.Error = cause.Error()
	rec.FilePath, rec.SizeBytes, rec.ChecksumSHA256 = "", 0, ""
	if id, err := s.store.CreateDBSnapshot(ctx, rec); err == nil {
		rec.ID = id
	}
	metrics.DBSnapshotsTotal.WithLabelValues(rec.Stack, "failed").Inc()
	s.logger.Emit(ctx, events.Event{
		Level: events.LevelError, Type: "db_snapshot.failed", Container: rec.SourceContainer, Actor: events.ActorSystem,
		Message:  fmt.Sprintf("database snapshot of volume %s before updating %s failed: %v", rec.Volume, rec.AppContainer, cause),
		Metadata: map[string]any{"stack": rec.Stack, "volume": rec.Volume, "app_container": rec.AppContainer},
	})
	return rec, cause
}

// coldArchive stops the database (if running), streams its volume into a
// file while hashing it, and starts the database again. A failure to
// restart is returned separately: the snapshot itself is still good.
func (s *Snapshotter) coldArchive(ctx context.Context, req SnapshotRequest) (path string, size int64, checksum string, err, restartErr error) {
	if !validStackName(req.Stack) {
		return "", 0, "", fmt.Errorf("stack name %q cannot be used as a backup directory", req.Stack), nil
	}
	info, err := s.docker.Inspect(ctx, req.Target.Container)
	if err != nil {
		return "", 0, "", fmt.Errorf("inspect database container: %w", err), nil
	}
	srcPath, err := volumeDestination(info, req.Target.Volume)
	if err != nil {
		return "", 0, "", err, nil
	}
	dir := filepath.Join(req.DataDir, "backups", req.Stack)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", 0, "", fmt.Errorf("create backups dir: %w", err), nil
	}
	if ok, err := hasFreeSpace(dir); err != nil {
		return "", 0, "", fmt.Errorf("check free disk space: %w", err), nil
	} else if !ok {
		return "", 0, "", fmt.Errorf("less than %s free under %s", MinFreeSpaceHuman, dir), nil
	}

	wasRunning := info.State != nil && info.State.Running
	if wasRunning {
		timeout := stopTimeout
		if err := s.docker.Stop(ctx, req.Target.Container, &timeout); err != nil {
			return "", 0, "", fmt.Errorf("stop database for a consistent snapshot: %w", err), nil
		}
	}

	path = filepath.Join(dir, time.Now().UTC().Format("20060102T150405.000Z")+".tar")
	size, checksum, err = s.copyVolume(ctx, req.Target.Container, srcPath, path)
	if wasRunning {
		restartErr = s.restart(context.WithoutCancel(ctx), req.Target.Container)
	}
	if err != nil {
		return "", 0, "", err, restartErr
	}
	return path, size, checksum, nil, restartErr
}

func (s *Snapshotter) copyVolume(ctx context.Context, containerName, srcPath, path string) (int64, string, error) {
	rc, err := s.docker.CopyFromContainer(ctx, containerName, srcPath)
	if err != nil {
		return 0, "", fmt.Errorf("read volume from database container: %w", err)
	}
	defer rc.Close() //nolint:errcheck // read side, nothing to recover

	partial := path + ".partial"
	f, err := os.OpenFile(partial, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // path built from a validated stack name and our own timestamp
	if err != nil {
		return 0, "", fmt.Errorf("create snapshot file: %w", err)
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, h), rc)
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(copyErr, syncErr, closeErr); err != nil {
		_ = os.Remove(partial)
		return 0, "", fmt.Errorf("write snapshot file: %w", err)
	}
	if err := os.Rename(partial, path); err != nil {
		_ = os.Remove(partial)
		return 0, "", fmt.Errorf("finalize snapshot file: %w", err)
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func (s *Snapshotter) restart(ctx context.Context, containerName string) error {
	if err := s.docker.Start(ctx, containerName); err != nil {
		return fmt.Errorf("restart database after snapshot: %w", err)
	}
	if err := s.docker.WaitHealthy(ctx, containerName, restartTimeout, restartStability); err != nil {
		return fmt.Errorf("database did not come back after snapshot: %w", err)
	}
	return nil
}

// prune enforces retention, then deletes the pruned files. A pruning
// failure is logged, never returned: it must not fail the snapshot that was
// just recorded.
func (s *Snapshotter) prune(ctx context.Context, stack string, keep int) {
	paths, err := s.store.PruneDBSnapshots(ctx, stack, keep)
	if err != nil {
		s.logger.Emit(ctx, events.Event{
			Level: events.LevelWarn, Type: "db_snapshot.prune_failed", Actor: events.ActorSystem,
			Message: fmt.Sprintf("could not prune old database snapshots for stack %s: %v", stack, err),
		})
		return
	}
	for _, p := range paths {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			s.logger.Emit(ctx, events.Event{
				Level: events.LevelWarn, Type: "db_snapshot.prune_failed", Actor: events.ActorSystem,
				Message: fmt.Sprintf("pruned snapshot record for stack %s but could not delete %s: %v", stack, p, err),
			})
		}
	}
}

// HelperSpec says how to start the restore helper: DoUpRo's own image, with
// the mount that holds the snapshot files, mounted read-only.
type HelperSpec struct {
	Image     string
	DataMount mount.Mount
}

// Restore puts snapshot rec back into its database container's volume: it
// verifies the file's checksum, stops the database, runs the restore
// helper (which empties the volume, then extracts the snapshot), and
// starts the database again. When the helper reports it failed before
// touching the volume, the database is restarted on its unchanged data;
// when it failed midway, the database is left stopped rather than started
// on a half-restored volume.
func (s *Snapshotter) Restore(ctx context.Context, rec store.DBSnapshotRecord, helper HelperSpec, actor events.Actor, actorID string) (err error) {
	defer func() {
		status := "succeeded"
		if err != nil {
			status = "failed"
			s.logger.Emit(ctx, events.Event{
				Level: events.LevelError, Type: "db_snapshot.restore_failed", Container: rec.SourceContainer,
				Actor: actor, ActorID: actorID, Message: fmt.Sprintf("restoring database snapshot %d failed: %v", rec.ID, err),
				Metadata: map[string]any{"snapshot_id": rec.ID, "stack": rec.Stack},
			})
		}
		metrics.DBSnapshotRestoresTotal.WithLabelValues(rec.Stack, status).Inc()
	}()

	if rec.Status != "created" {
		return fmt.Errorf("snapshot %d is not restorable (status %s)", rec.ID, rec.Status)
	}
	if err := verifyChecksum(rec.FilePath, rec.ChecksumSHA256); err != nil {
		return err
	}
	info, err := s.docker.Inspect(ctx, rec.SourceContainer)
	if err != nil {
		return fmt.Errorf("inspect database container %s: %w", rec.SourceContainer, err)
	}
	if _, err := volumeDestination(info, rec.Volume); err != nil {
		return err
	}

	s.logger.Emit(ctx, events.Event{
		Level: events.LevelWarn, Type: "db_snapshot.restore_started", Container: rec.SourceContainer, Actor: actor, ActorID: actorID,
		Message: fmt.Sprintf("restoring database snapshot %d (taken %s, paired with %s @ %s) into volume %s",
			rec.ID, rec.CreatedAt.Format(time.RFC3339), rec.AppContainer, rec.AppImageDigest, rec.Volume),
		Metadata: map[string]any{"snapshot_id": rec.ID, "stack": rec.Stack, "app_image_digest": rec.AppImageDigest},
	})

	wasRunning := info.State != nil && info.State.Running
	if wasRunning {
		timeout := stopTimeout
		if err := s.docker.Stop(ctx, rec.SourceContainer, &timeout); err != nil {
			return fmt.Errorf("stop database before restore: %w", err)
		}
	}

	exitCode, helperErr := s.runHelper(ctx, rec, helper)
	if helperErr != nil {
		if exitCode == ExitCodeUntouched && wasRunning {
			if err := s.restart(context.WithoutCancel(ctx), rec.SourceContainer); err != nil {
				return errors.Join(fmt.Errorf("restore aborted before touching the volume: %w", helperErr), err)
			}
			return fmt.Errorf("restore aborted before touching the volume (database restarted unchanged): %w", helperErr)
		}
		if exitCode == ExitCodeUntouched {
			return fmt.Errorf("restore aborted before touching the volume: %w", helperErr)
		}
		return fmt.Errorf("restore failed partway; %s left stopped because its volume may be incomplete, retry the restore: %w",
			rec.SourceContainer, helperErr)
	}

	if wasRunning {
		if err := s.restart(context.WithoutCancel(ctx), rec.SourceContainer); err != nil {
			return fmt.Errorf("volume restored but the database did not start: %w", err)
		}
	}
	s.logger.Emit(ctx, events.Event{
		Level: events.LevelWarn, Type: "db_snapshot.restore_succeeded", Container: rec.SourceContainer, Actor: actor, ActorID: actorID,
		Message:  fmt.Sprintf("database snapshot %d restored into volume %s", rec.ID, rec.Volume),
		Metadata: map[string]any{"snapshot_id": rec.ID, "stack": rec.Stack},
	})
	return nil
}

// runHelper runs the restore helper container to completion and returns
// its exit code. The helper gets no network, only the capabilities needed
// to recreate files with their original owners, the snapshot directory
// read-only, and the target volume.
func (s *Snapshotter) runHelper(ctx context.Context, rec store.DBSnapshotRecord, helper HelperSpec) (int64, error) {
	if helper.Image == "" {
		return -1, errors.New("restore helper image unknown")
	}
	dataMount := helper.DataMount
	dataMount.ReadOnly = true
	cfg := &container.Config{
		Image:  helper.Image,
		Cmd:    strslice.StrSlice{RestoreHelperCommand, "--archive", rec.FilePath, "--target", restoreTargetPath},
		User:   "0:0",
		Labels: map[string]string{"doupro.enable": "false", "doupro.restore-helper": "true"},
	}
	hostCfg := &container.HostConfig{
		NetworkMode: "none",
		CapDrop:     strslice.StrSlice{"ALL"},
		CapAdd:      strslice.StrSlice{"CHOWN", "DAC_OVERRIDE", "FOWNER"},
		SecurityOpt: []string{"no-new-privileges"},
		Mounts: []mount.Mount{
			dataMount,
			{Type: mount.TypeVolume, Source: rec.Volume, Target: restoreTargetPath},
		},
	}
	name := fmt.Sprintf("doupro-restore-%d-%d", rec.ID, time.Now().Unix())
	id, err := s.docker.Create(ctx, cfg, hostCfg, nil, name)
	if err != nil {
		return -1, fmt.Errorf("create restore helper: %w", err)
	}
	defer func() { _ = s.docker.Remove(context.WithoutCancel(ctx), id, true) }()
	if err := s.docker.Start(ctx, id); err != nil {
		return ExitCodeUntouched, fmt.Errorf("start restore helper: %w", err)
	}
	code, err := s.docker.WaitExited(ctx, id)
	if err != nil {
		return -1, err
	}
	if code != 0 {
		logs, _ := s.docker.Logs(context.WithoutCancel(ctx), id)
		return code, fmt.Errorf("restore helper exited with code %d: %s", code, lastLines(logs, 5))
	}
	return 0, nil
}

func volumeDestination(info container.InspectResponse, volume string) (string, error) {
	for _, m := range info.Mounts {
		if m.Type == mount.TypeVolume && m.Name == volume {
			return m.Destination, nil
		}
	}
	return "", fmt.Errorf("volume %q is not mounted in container %s (the %s label needs the full Docker volume name)",
		volume, strings.TrimPrefix(info.Name, "/"), LabelBackupVolume)
}

func verifyChecksum(path, want string) error {
	f, err := os.Open(path) //nolint:gosec // path comes from our own store
	if err != nil {
		return fmt.Errorf("open snapshot file: %w", err)
	}
	defer f.Close() //nolint:errcheck // read-only
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("read snapshot file: %w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("snapshot file %s does not match its recorded checksum; refusing to restore it", path)
	}
	return nil
}

// validStackName reports whether stack is safe as a single directory name.
func validStackName(stack string) bool {
	return stack != "" && stack != "." && stack != ".." && !strings.ContainsAny(stack, `/\`) && !strings.Contains(stack, "\x00")
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}
