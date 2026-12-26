//go:build !windows

package utils

import "golang.org/x/sys/unix"

// FreeDiskSpace returns the bytes this user can still write on the filesystem holding dir.
func FreeDiskSpace(dir string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil //nolint:gosec,unconvert // the field types differ by platform
}
