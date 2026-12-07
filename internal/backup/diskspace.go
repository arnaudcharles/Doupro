package backup

import "golang.org/x/sys/unix"

// MinFreeSpaceHuman is shown in the "refusing snapshot" error — keep it
// in sync with the check below.
const MinFreeSpaceHuman = "512 MiB"

// minFreeSpaceBytes is a conservative floor: a snapshot that fills the
// data volume could take down the daemon's own SQLite database sharing
// that mount, which is a worse outcome than skipping one backup.
const minFreeSpaceBytes = 512 * 1024 * 1024

// hasFreeSpace reports whether dir's filesystem has at least
// minFreeSpaceBytes available to an unprivileged writer.
func hasFreeSpace(dir string) (bool, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return false, err
	}
	available := st.Bavail * uint64(st.Bsize) //nolint:gosec // both operands are non-negative filesystem stats
	return available >= uint64(minFreeSpaceBytes), nil
}
