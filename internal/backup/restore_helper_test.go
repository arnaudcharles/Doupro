package backup

import (
	"archive/tar"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type tarEntry struct {
	name, body, link string
	typ              byte
	mode             int64
}

func writeTar(t *testing.T, entries []tarEntry) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "snap.tar")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	mtime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: e.mode, ModTime: mtime, Linkname: e.link,
			Uid: os.Getuid(), Gid: os.Getgid()}
		if e.typ == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// A volume as Docker's archive endpoint returns it: everything under the
// mount point's base name ("data" for /var/lib/postgresql/data).
func pgLikeArchive(t *testing.T) string {
	return writeTar(t, []tarEntry{
		{name: "data/", typ: tar.TypeDir, mode: 0o700},
		{name: "data/PG_VERSION", typ: tar.TypeReg, body: "16\n", mode: 0o600},
		{name: "data/base/", typ: tar.TypeDir, mode: 0o700},
		{name: "data/base/1/", typ: tar.TypeDir, mode: 0o700},
		{name: "data/base/1/1259", typ: tar.TypeReg, body: "relation", mode: 0o600},
		{name: "data/latest", typ: tar.TypeSymlink, link: "base/1"},
		{name: "data/hardlink", typ: tar.TypeLink, link: "data/PG_VERSION"},
	})
}

func TestRunRestoreHelperReplacesTargetContents(t *testing.T) {
	archive := pgLikeArchive(t)
	target := t.TempDir()
	// State the snapshot does not contain must not survive the restore:
	// leftovers like these are what corrupt a restored database.
	if err := os.WriteFile(filepath.Join(target, "PG_VERSION"), []byte("17\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(target, "pg_wal"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "pg_wal", "000000010000000000000002"), []byte("newer wal"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := RunRestoreHelper(archive, target); err != nil {
		t.Fatalf("RunRestoreHelper() = %v", err)
	}

	if got, _ := os.ReadFile(filepath.Join(target, "PG_VERSION")); string(got) != "16\n" {
		t.Errorf("PG_VERSION = %q, want the snapshot's 16", got)
	}
	if _, err := os.Stat(filepath.Join(target, "pg_wal")); !os.IsNotExist(err) {
		t.Errorf("pg_wal created after the snapshot still exists (err=%v)", err)
	}
	if got, _ := os.ReadFile(filepath.Join(target, "base", "1", "1259")); string(got) != "relation" {
		t.Errorf("nested file = %q", got)
	}
	if link, err := os.Readlink(filepath.Join(target, "latest")); err != nil || link != "base/1" {
		t.Errorf("symlink = %q, %v", link, err)
	}
	if got, _ := os.ReadFile(filepath.Join(target, "hardlink")); string(got) != "16\n" {
		t.Errorf("hard link content = %q", got)
	}
	fi, err := os.Stat(filepath.Join(target, "PG_VERSION"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("file mode = %v, want 0600", fi.Mode().Perm())
	}
	if !fi.ModTime().Equal(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Errorf("file mtime = %v, want the archive's", fi.ModTime())
	}
	root, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if root.Mode().Perm() != 0o700 {
		t.Errorf("target mode = %v, want the snapshot root's 0700 (Postgres refuses a looser data directory)", root.Mode().Perm())
	}
}

func TestRunRestoreHelperRejectsUnsafeArchivesWithoutTouchingTarget(t *testing.T) {
	cases := map[string][]tarEntry{
		"path escaping the target": {
			{name: "data/", typ: tar.TypeDir, mode: 0o700},
			{name: "data/../../etc/passwd", typ: tar.TypeReg, body: "x", mode: 0o600},
		},
		"second top-level directory": {
			{name: "data/", typ: tar.TypeDir, mode: 0o700},
			{name: "other/file", typ: tar.TypeReg, body: "x", mode: 0o600},
		},
		"hard link outside the archive": {
			{name: "data/", typ: tar.TypeDir, mode: 0o700},
			{name: "data/l", typ: tar.TypeLink, link: "../../etc/shadow"},
		},
		"device node": {
			{name: "data/", typ: tar.TypeDir, mode: 0o700},
			{name: "data/dev", typ: tar.TypeChar, mode: 0o600},
		},
		"top-level entry is a file": {
			{name: "data", typ: tar.TypeReg, body: "x", mode: 0o600},
		},
		"empty archive": {},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			archive := writeTar(t, entries)
			target := t.TempDir()
			sentinel := filepath.Join(target, "keep-me")
			if err := os.WriteFile(sentinel, []byte("live data"), 0o600); err != nil {
				t.Fatal(err)
			}
			err := RunRestoreHelper(archive, target)
			if !errors.Is(err, ErrTargetUntouched) {
				t.Fatalf("RunRestoreHelper() = %v, want ErrTargetUntouched", err)
			}
			if got, _ := os.ReadFile(sentinel); string(got) != "live data" {
				t.Fatal("the target was modified even though the archive was rejected up front")
			}
		})
	}
}

func TestRunRestoreHelperRefusesToWriteThroughSymlink(t *testing.T) {
	outside := t.TempDir()
	archive := writeTar(t, []tarEntry{
		{name: "data/", typ: tar.TypeDir, mode: 0o700},
		{name: "data/escape", typ: tar.TypeSymlink, link: outside},
		{name: "data/escape/pwned", typ: tar.TypeReg, body: "x", mode: 0o600},
	})
	err := RunRestoreHelper(archive, t.TempDir())
	if err == nil {
		t.Fatal("expected an error for a file written through a symbolic link")
	}
	if _, statErr := os.Stat(filepath.Join(outside, "pwned")); !os.IsNotExist(statErr) {
		t.Fatal("a file was written outside the target through a symbolic link")
	}
}

func TestRunRestoreHelperMissingArchiveLeavesTargetUntouched(t *testing.T) {
	err := RunRestoreHelper(filepath.Join(t.TempDir(), "missing.tar"), t.TempDir())
	if !errors.Is(err, ErrTargetUntouched) {
		t.Fatalf("RunRestoreHelper() = %v, want ErrTargetUntouched", err)
	}
}

func TestVerifyChecksum(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	const sha256abc = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if err := verifyChecksum(path, sha256abc); err != nil {
		t.Fatalf("verifyChecksum(correct) = %v", err)
	}
	if err := verifyChecksum(path, "deadbeef"); err == nil {
		t.Fatal("verifyChecksum accepted a wrong checksum")
	}
}
