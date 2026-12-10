//go:build unix

package torrent

// storagedev_unix.go: the identity of the filesystem a save folder sits on.
// It answers "is this still the same disk?" for the check that stops a write
// when a mount has gone away: the folder of an unmounted mount point is still
// there, but on the filesystem underneath.

import (
	"os"
	"syscall"
)

// storageDevice returns the filesystem identity of path. ok is false when the
// path cannot be read or the platform does not report a identity.
func storageDevice(path string) (uint64, bool) {
	if path == "" {
		return 0, false
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true
}
