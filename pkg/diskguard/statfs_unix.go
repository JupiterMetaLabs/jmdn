//go:build linux || darwin || freebsd

package diskguard

import "syscall"

// freeBytes returns the bytes available to an unprivileged user on the
// filesystem holding path (statfs f_bavail × f_bsize).
func freeBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil //nolint:gosec,unconvert // Bsize is a positive block size; its type differs per OS
}
