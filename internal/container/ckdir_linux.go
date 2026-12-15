package container

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

// memCheckpointDir returns a directory in memory (tmpfs) for checkpoints,
// or "" to keep them with the container. A checkpoint lives only until the
// copy has restored it, but the copy maps its RAM from the file
// (vm.PhysMem.Load), so the file's pages stay in use after it is removed.
// On a disk file system the kernel then writes them out all the same, some
// seconds later: 37 MB per fork of a PostgreSQL container, for nothing.
//
// The directory is /dev/shm/bacon-UID. /dev/shm is shared by all users, so it
// is only used if it is tmpfs and the directory is this user's alone.
var memCheckpointDir = sync.OnceValue(func() string {
	var fs unix.Statfs_t
	if unix.Statfs("/dev/shm", &fs) != nil || fs.Type != unix.TMPFS_MAGIC {
		return ""
	}
	uid := os.Getuid()
	dir := filepath.Join("/dev/shm", fmt.Sprintf("bacon-%d", uid))
	os.Mkdir(dir, 0o700)
	var st unix.Stat_t
	if unix.Lstat(dir, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR ||
		int(st.Uid) != uid || st.Mode&0o077 != 0 {
		return ""
	}
	return dir
})
