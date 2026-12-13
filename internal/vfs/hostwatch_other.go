//go:build !windows && !darwin && !linux

package vfs

import (
	"errors"
	"os"
)

// HostWatchSupported reports whether WatchHost works on this OS.
const HostWatchSupported = false

// WatchHost is only implemented on Windows so far; bind mounts then do not
// follow changes that host programs make (inotify inside the container
// still sees the container's own changes).
func WatchHost(root *Inode, only string, notify HostNotify) (stop func(), err error) {
	return nil, &os.PathError{Op: "watch", Path: root.Host, Err: errors.ErrUnsupported}
}
