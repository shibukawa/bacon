package container

import "testing"

// TestFileLocks runs testdata/flock: flock, POSIX record locks and OFD locks
// exclude other processes of the container, with the owners, inheritance,
// splitting, deadlock detection and waits of Linux.
func TestFileLocks(t *testing.T) {
	runGuestGo(t, "flock")
}
