//go:build !linux && !darwin && !freebsd

package diskguard

import "errors"

// freeBytes is not implemented off unix; the path is reported unreadable and
// skipped, so the guard never blocks there.
func freeBytes(string) (uint64, error) {
	return 0, errors.New("disk guard: free-space check not supported on this OS")
}
