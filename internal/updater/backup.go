package updater

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/docker/docker/api/types/mount"

	"github.com/arnaudcharles/doupro/internal/backup"
	"github.com/arnaudcharles/doupro/internal/events"
)

// ErrSnapshotNotFound is returned by RestoreDBSnapshot for an unknown id.
var ErrSnapshotNotFound = errors.New("database snapshot not found")

// ConfigureBackups enables opt-in database-volume snapshots
// (docs/containers.md "Database snapshots"). Until it is called, Update
// never attempts one and RestoreDBSnapshot refuses.
func (u *Updater) ConfigureBackups(snapshotter *backup.Snapshotter, dataDir string) {
	u.snapshotter = snapshotter
	u.dataDir = dataDir
}

// snapshotBeforeUpdate takes a database snapshot when appName's stack has a
// container labeled backup.LabelBackupVolume, pairing it with appImageID,
// the image the application runs before this update. A failure never
// blocks the update: it is recorded, logged and notified. The database
// container is held under the same per-container operation guard as
// updates and rollbacks while it is stopped for the snapshot, unless it is
// appName itself, whose guard the caller already holds.
func (u *Updater) snapshotBeforeUpdate(ctx context.Context, appName, stack, appImageID string) {
	if u.snapshotter == nil || stack == "" {
		return
	}
	target, ok, err := u.snapshotter.Candidate(ctx, stack)
	req := backup.SnapshotRequest{DataDir: u.dataDir, Stack: stack, Target: target, AppContainer: appName, AppImageID: appImageID}
	if err != nil {
		u.snapshotter.RecordSkipped(ctx, req, err)
		u.notifier.Notify(ctx, "db_snapshot.failed", appName, stack, fmt.Sprintf("database snapshot before updating %s failed: %v", appName, err))
		return
	}
	if !ok {
		return
	}
	if target.Container != appName {
		finish, guardErr := u.beginOperation(target.Container, "snapshot", events.ActorSystem, "")
		if guardErr != nil {
			err := fmt.Errorf("database container %s is busy: %w", target.Container, guardErr)
			u.snapshotter.RecordSkipped(ctx, req, err)
			u.notifier.Notify(ctx, "db_snapshot.failed", appName, stack, fmt.Sprintf("database snapshot before updating %s skipped: %v", appName, err))
			return
		}
		defer finish()
	}
	if _, err := u.snapshotter.Snapshot(ctx, req); err != nil {
		u.notifier.Notify(ctx, "db_snapshot.failed", target.Container, stack,
			fmt.Sprintf("database snapshot of %s before updating %s: %v", target.Container, appName, err))
	}
}

// RestoreDBSnapshot restores snapshot id into its database container's
// volume. Always an explicit operator action, never part of Rollback. It
// holds the database container's operation guard for the whole restore.
func (u *Updater) RestoreDBSnapshot(ctx context.Context, id int64, actor events.Actor, actorID string) error {
	if u.snapshotter == nil {
		return errors.New("database snapshots are not enabled on this daemon")
	}
	rec, ok, err := u.store.GetDBSnapshot(ctx, id)
	if err != nil {
		return fmt.Errorf("look up snapshot %d: %w", id, err)
	}
	if !ok {
		return ErrSnapshotNotFound
	}
	finish, err := u.beginOperation(rec.SourceContainer, "restore", actor, actorID)
	if err != nil {
		return err
	}
	defer finish()

	helper, err := u.restoreHelperSpec(ctx)
	if err != nil {
		return fmt.Errorf("prepare restore helper: %w", err)
	}
	err = u.snapshotter.Restore(ctx, rec, helper, actor, actorID)
	if err != nil {
		u.notifier.Notify(ctx, "db_snapshot.restore_failed", rec.SourceContainer, rec.Stack,
			fmt.Sprintf("restoring database snapshot %d into %s failed: %v", id, rec.SourceContainer, err))
		return err
	}
	u.notifier.Notify(ctx, "db_snapshot.restore_succeeded", rec.SourceContainer, rec.Stack,
		fmt.Sprintf("database snapshot %d (taken %s) restored into %s", id, rec.CreatedAt.Format("2006-01-02 15:04 UTC"), rec.SourceContainer))
	return nil
}

// restoreHelperSpec describes the restore helper: this daemon's own image,
// plus the mount holding the data directory, so the helper sees snapshot
// files at the same paths the daemon recorded them under.
func (u *Updater) restoreHelperSpec(ctx context.Context) (backup.HelperSpec, error) {
	selfID, err := u.selfContainerID(ctx)
	if err != nil {
		return backup.HelperSpec{}, fmt.Errorf("identify DoUpRo's own container: %w", err)
	}
	self, err := u.docker.Inspect(ctx, selfID)
	if err != nil {
		return backup.HelperSpec{}, fmt.Errorf("inspect DoUpRo's own container: %w", err)
	}
	for _, point := range self.Mounts {
		dest := strings.TrimSuffix(point.Destination, "/")
		if u.dataDir != dest && !strings.HasPrefix(u.dataDir, dest+"/") {
			continue
		}
		source := point.Source
		if point.Type == mount.TypeVolume {
			source = point.Name
		}
		return backup.HelperSpec{
			Image:     self.Image,
			DataMount: mount.Mount{Type: point.Type, Source: source, Target: point.Destination, ReadOnly: true},
		}, nil
	}
	return backup.HelperSpec{}, fmt.Errorf("no mount covers the data directory %s", u.dataDir)
}

// RunningImageIDs maps container names to the image ID they run now, for
// comparing against a snapshot's paired image. Nil without a Docker client.
func (u *Updater) RunningImageIDs(ctx context.Context) map[string]string {
	if u.docker == nil {
		return nil
	}
	items, err := u.docker.List(ctx)
	if err != nil {
		return nil
	}
	out := make(map[string]string, len(items))
	for _, c := range items {
		out[c.Name] = c.ImageID
	}
	return out
}
