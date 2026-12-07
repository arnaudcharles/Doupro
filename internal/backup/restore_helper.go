package backup

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// ErrTargetUntouched wraps a restore failure that happened before the
// target volume was modified (bad archive, unreadable file, ...). The
// hidden db-restore-helper command maps it to ExitCodeUntouched.
var ErrTargetUntouched = errors.New("target volume left untouched")

// RunRestoreHelper replaces the contents of target with archive, a tar
// stream as produced by the Engine API's container-archive endpoint for a
// volume's mount point: every entry sits under one top-level directory
// (the mount point's base name), which maps onto target itself.
//
// The whole archive is validated before anything is deleted. Ownership,
// permissions and modification times are restored from the archive;
// entries that would escape target, or be written through a symbolic
// link, are rejected.
func RunRestoreHelper(archive, target string) error {
	info, err := os.Stat(target)
	if err != nil {
		return fmt.Errorf("%w: stat target: %v", ErrTargetUntouched, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: target %s is not a directory", ErrTargetUntouched, target)
	}
	if err := validateArchive(archive); err != nil {
		return fmt.Errorf("%w: %v", ErrTargetUntouched, err)
	}
	if err := emptyDir(target); err != nil {
		return fmt.Errorf("empty target: %w", err)
	}
	if err := extractArchive(archive, target); err != nil {
		return fmt.Errorf("extract snapshot: %w", err)
	}
	return nil
}

// relativeName maps a tar entry name onto a path relative to target by
// dropping its top-level directory. It returns "" for the top-level
// directory itself.
func relativeName(name, root string) (string, error) {
	clean := filepath.Clean("/" + strings.TrimPrefix(name, "./"))
	parts := strings.SplitN(strings.TrimPrefix(clean, "/"), "/", 2)
	if parts[0] != root {
		return "", fmt.Errorf("entry %q is outside the archive's top-level directory %q", name, root)
	}
	if len(parts) == 1 {
		return "", nil
	}
	rel := parts[1]
	if rel == "" || rel == ".." || strings.HasPrefix(rel, "../") || filepath.IsAbs(rel) {
		return "", fmt.Errorf("entry %q escapes the target", name)
	}
	return rel, nil
}

func topLevel(name string) string {
	clean := strings.TrimPrefix(filepath.Clean("/"+strings.TrimPrefix(name, "./")), "/")
	return strings.SplitN(clean, "/", 2)[0]
}

func validateArchive(archive string) error {
	f, err := os.Open(archive) //nolint:gosec // path given by the daemon, checksum-verified before the helper starts
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer f.Close() //nolint:errcheck // read-only

	tr := tar.NewReader(f)
	root := ""
	entries := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read archive: %w", err)
		}
		if root == "" {
			root = topLevel(hdr.Name)
			if root == "" || root == ".." {
				return fmt.Errorf("archive has no top-level directory (first entry %q)", hdr.Name)
			}
		}
		rel, err := relativeName(hdr.Name, root)
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir, tar.TypeReg, tar.TypeSymlink: //nolint:staticcheck // TypeRegA is folded into TypeReg by archive/tar
		case tar.TypeLink:
			if _, err := relativeName(hdr.Linkname, root); err != nil {
				return fmt.Errorf("hard link %q: %w", hdr.Name, err)
			}
		default:
			return fmt.Errorf("entry %q has unsupported type %q", hdr.Name, string(hdr.Typeflag))
		}
		if rel == "" && hdr.Typeflag != tar.TypeDir {
			return fmt.Errorf("top-level entry %q is not a directory", hdr.Name)
		}
		if _, err := io.Copy(io.Discard, tr); err != nil {
			return fmt.Errorf("read archive entry %q: %w", hdr.Name, err)
		}
		entries++
	}
	if entries == 0 {
		return errors.New("archive is empty")
	}
	return nil
}

// emptyDir removes everything inside dir but not dir itself (a volume's
// mount point cannot be removed). RemoveAll never follows symbolic links.
func emptyDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

type dirAttrs struct {
	path string
	hdr  *tar.Header
}

func extractArchive(archive, target string) error {
	f, err := os.Open(archive) //nolint:gosec // see validateArchive
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer f.Close() //nolint:errcheck // read-only

	tr := tar.NewReader(f)
	root := ""
	// Directory permissions and times are applied last: a read-only
	// directory would otherwise block writing its own contents, and
	// creating children changes a directory's modification time.
	var dirs []dirAttrs
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if root == "" {
			root = topLevel(hdr.Name)
		}
		rel, err := relativeName(hdr.Name, root)
		if err != nil {
			return err
		}
		if rel == "" {
			dirs = append(dirs, dirAttrs{path: target, hdr: hdr})
			continue
		}
		dst := filepath.Join(target, rel)
		if err := checkNoSymlinkParents(target, rel); err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.Mkdir(dst, 0o700); err != nil && !os.IsExist(err) {
				return err
			}
			dirs = append(dirs, dirAttrs{path: dst, hdr: hdr})
		case tar.TypeReg:
			if err := writeFile(dst, tr, hdr); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := os.Symlink(hdr.Linkname, dst); err != nil {
				return err
			}
			if err := chown(dst, hdr); err != nil {
				return err
			}
		case tar.TypeLink:
			linkRel, err := relativeName(hdr.Linkname, root)
			if err != nil {
				return err
			}
			if err := os.Link(filepath.Join(target, linkRel), dst); err != nil {
				return err
			}
		}
	}
	sort.SliceStable(dirs, func(i, j int) bool { return len(dirs[i].path) > len(dirs[j].path) })
	for _, d := range dirs {
		if err := chown(d.path, d.hdr); err != nil {
			return err
		}
		if err := os.Chmod(d.path, os.FileMode(d.hdr.Mode).Perm()|modeBits(d.hdr.Mode)); err != nil {
			return err
		}
		if err := os.Chtimes(d.path, d.hdr.ModTime, d.hdr.ModTime); err != nil {
			return err
		}
	}
	return nil
}

func writeFile(dst string, r io.Reader, hdr *tar.Header) error {
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // dst validated by relativeName and checkNoSymlinkParents
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, r); err != nil { //nolint:gosec // size bounded by the checksum-verified archive the daemon wrote
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := chown(dst, hdr); err != nil {
		return err
	}
	if err := os.Chmod(dst, os.FileMode(hdr.Mode).Perm()|modeBits(hdr.Mode)); err != nil {
		return err
	}
	return os.Chtimes(dst, hdr.ModTime, hdr.ModTime)
}

// modeBits keeps setuid/setgid/sticky, which os.FileMode encodes outside
// the permission bits.
func modeBits(mode int64) os.FileMode {
	var m os.FileMode
	if mode&04000 != 0 {
		m |= os.ModeSetuid
	}
	if mode&02000 != 0 {
		m |= os.ModeSetgid
	}
	if mode&01000 != 0 {
		m |= os.ModeSticky
	}
	return m
}

// chown restores ownership. Without root (tests, local runs) it is a
// best-effort no-op; as root, a failure is a real error.
func chown(path string, hdr *tar.Header) error {
	if err := os.Lchown(path, hdr.Uid, hdr.Gid); err != nil {
		if os.Geteuid() != 0 {
			return nil
		}
		return err
	}
	return nil
}

// checkNoSymlinkParents rejects rel when any existing parent directory
// between target and rel is a symbolic link, so a crafted archive cannot
// write outside target by first creating a link and then a path through it.
func checkNoSymlinkParents(target, rel string) error {
	dir := filepath.Dir(rel)
	if dir == "." {
		return nil
	}
	cur := target
	for _, part := range strings.Split(dir, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			return fmt.Errorf("parent of %q: %w", rel, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("entry %q would be written through symbolic link %q", rel, cur)
		}
		if !fi.IsDir() {
			return fmt.Errorf("parent of %q is not a directory", rel)
		}
	}
	return nil
}
