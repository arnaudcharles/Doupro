package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func openTestStore(t *testing.T) *Store {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "doupro.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestCreateAndListDBSnapshots(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	id, err := st.CreateDBSnapshot(ctx, DBSnapshotRecord{
		Stack: "myapp", Volume: "myapp_db_data", SourceContainer: "c1",
		FilePath: "/data/backups/myapp/a.tar", SizeBytes: 1024, ChecksumSHA256: "abc",
		AppContainer: "myapp-web", AppImageDigest: "sha256:app1", Status: "created",
	})
	if err != nil {
		t.Fatal(err)
	}
	if id == 0 {
		t.Fatal("expected non-zero id")
	}

	if _, err := st.CreateDBSnapshot(ctx, DBSnapshotRecord{
		Stack: "other", Volume: "other_data", SourceContainer: "c2",
		FilePath: "/data/backups/other/a.tar", Status: "failed", Error: "boom",
	}); err != nil {
		t.Fatal(err)
	}

	all, err := st.ListDBSnapshots(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("expected 2 snapshots across all stacks, got %d", len(all))
	}

	scoped, err := st.ListDBSnapshots(ctx, "myapp")
	if err != nil {
		t.Fatal(err)
	}
	if len(scoped) != 1 || scoped[0].Stack != "myapp" || scoped[0].AppImageDigest != "sha256:app1" {
		t.Fatalf("scoped list = %+v", scoped)
	}

	rec, ok, err := st.GetDBSnapshot(ctx, id)
	if err != nil || !ok {
		t.Fatalf("get: ok=%v err=%v", ok, err)
	}
	if rec.ChecksumSHA256 != "abc" || rec.SizeBytes != 1024 || rec.AppContainer != "myapp-web" || rec.AppImageDigest != "sha256:app1" {
		t.Fatalf("get returned %+v", rec)
	}

	if _, ok, err := st.GetDBSnapshot(ctx, 999); err != nil || ok {
		t.Fatalf("expected not found for missing id, ok=%v err=%v", ok, err)
	}
}

func TestLatestDBSnapshotOnlyConsidersCreated(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	if _, ok, _ := st.LatestDBSnapshot(ctx, "myapp"); ok {
		t.Fatal("expected no snapshot yet")
	}

	older := time.Now().UTC().Add(-time.Hour)
	newer := time.Now().UTC()
	if _, err := st.CreateDBSnapshot(ctx, DBSnapshotRecord{
		Stack: "myapp", Volume: "v", SourceContainer: "c1", FilePath: "a.tar", Status: "created", CreatedAt: older,
	}); err != nil {
		t.Fatal(err)
	}
	failedID, err := st.CreateDBSnapshot(ctx, DBSnapshotRecord{
		Stack: "myapp", Volume: "v", SourceContainer: "c1", FilePath: "b.tar", Status: "failed", CreatedAt: newer,
	})
	if err != nil {
		t.Fatal(err)
	}

	latest, ok, err := st.LatestDBSnapshot(ctx, "myapp")
	if err != nil || !ok {
		t.Fatalf("expected a latest created snapshot, ok=%v err=%v", ok, err)
	}
	if latest.FilePath != "a.tar" {
		t.Fatalf("expected the only *created* snapshot even though a newer *failed* one exists, got %+v", latest)
	}
	if latest.ID == failedID {
		t.Fatal("latest must never be the failed attempt")
	}
}

func TestPruneDBSnapshotsKeepsNewestAndReturnsPrunedPaths(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	base := time.Now().UTC().Add(-time.Hour)
	var paths []string
	for i := 0; i < 5; i++ {
		p := filepath.Join("backups", "myapp", string(rune('a'+i))+".tar")
		paths = append(paths, p)
		if _, err := st.CreateDBSnapshot(ctx, DBSnapshotRecord{
			Stack: "myapp", Volume: "v", SourceContainer: "c1", FilePath: p, Status: "created",
			CreatedAt: base.Add(time.Duration(i) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}
	// A failed attempt must never be pruned nor counted against retention.
	if _, err := st.CreateDBSnapshot(ctx, DBSnapshotRecord{
		Stack: "myapp", Volume: "v", SourceContainer: "c1", FilePath: "failed.tar", Status: "failed",
		CreatedAt: base.Add(10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	pruned, err := st.PruneDBSnapshots(ctx, "myapp", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(pruned) != 3 {
		t.Fatalf("expected the 3 oldest created snapshots pruned, got %v", pruned)
	}
	for _, p := range pruned {
		if p == paths[3] || p == paths[4] {
			t.Fatalf("pruned the newest snapshots: %v", pruned)
		}
	}

	remaining, err := st.ListDBSnapshots(ctx, "myapp")
	if err != nil {
		t.Fatal(err)
	}
	createdRemaining := 0
	for _, r := range remaining {
		if r.Status == "created" {
			createdRemaining++
		}
	}
	if createdRemaining != 2 {
		t.Fatalf("expected 2 created snapshots left, got %d (%+v)", createdRemaining, remaining)
	}
	// The failed attempt survives retention untouched.
	foundFailed := false
	for _, r := range remaining {
		if r.Status == "failed" {
			foundFailed = true
		}
	}
	if !foundFailed {
		t.Fatal("expected the failed attempt to survive pruning")
	}
}

func TestDBSnapshotRetentionSetting(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	n, err := st.GetDBSnapshotRetention(ctx)
	if err != nil || n != DefaultDBSnapshotRetention {
		t.Fatalf("expected default retention %d, got %d (err=%v)", DefaultDBSnapshotRetention, n, err)
	}

	if err := st.SetDBSnapshotRetention(ctx, 10); err != nil {
		t.Fatal(err)
	}
	n, err = st.GetDBSnapshotRetention(ctx)
	if err != nil || n != 10 {
		t.Fatalf("expected retention 10, got %d (err=%v)", n, err)
	}
}

func TestLatestDBSnapshotForAppIsPerApplicationContainer(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	base := time.Now().UTC().Add(-time.Hour)
	for i, app := range []string{"web", "worker", "web"} {
		if _, err := st.CreateDBSnapshot(ctx, DBSnapshotRecord{
			Stack: "myapp", Volume: "v", SourceContainer: "db", FilePath: app + string(rune('0'+i)) + ".tar",
			AppContainer: app, AppImageDigest: "sha256:" + app, Status: "created", CreatedAt: base.Add(time.Duration(i) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.CreateDBSnapshot(ctx, DBSnapshotRecord{
		Stack: "myapp", Volume: "v", SourceContainer: "db", AppContainer: "web", Status: "failed",
		CreatedAt: base.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	got, ok, err := st.LatestDBSnapshotForApp(ctx, "web")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if got.FilePath != "web2.tar" {
		t.Fatalf("got %+v, want the newest *successful* snapshot paired with web", got)
	}
	if _, ok, _ := st.LatestDBSnapshotForApp(ctx, "unknown"); ok {
		t.Fatal("expected no snapshot for an app that was never updated")
	}
}

func TestDBSnapshotRetentionOutOfRangeFallsBackToDefault(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if err := st.SetSetting(ctx, dbSnapshotRetentionKey, "0"); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.GetDBSnapshotRetention(ctx); n != DefaultDBSnapshotRetention {
		t.Fatalf("retention = %d, want default %d for a stored 0", n, DefaultDBSnapshotRetention)
	}
}
