package vfs

import (
	"os"

	"golang.org/x/sys/unix"
)

// fullFsync makes the syncs of guests wait for the drive to empty its cache
// (BACON_FULLFSYNC=1).
var fullFsync = os.Getenv("BACON_FULLFSYNC") == "1"

// syncHostFile makes what a guest wrote to f durable, for fsync, fdatasync
// and O_DSYNC. By default it is F_BARRIERFSYNC: the drive writes what came
// before before what comes after, without being made to empty its cache.
// What a database wrote stays consistent; a loss of power may lose its last
// transactions. The VMs of other engines on macOS seem to give no more (an
// estimate). On an M3 it takes ~0.5 ms where F_FULLFSYNC, which os.File.Sync does and
// BACON_FULLFSYNC=1 asks for, takes ~5 ms. File systems without
// barriers get os.File.Sync.
func syncHostFile(f *os.File) error {
	if fullFsync {
		return f.Sync()
	}
	rc, err := f.SyscallConn()
	if err != nil {
		return f.Sync()
	}
	var ferr error
	if err := rc.Control(func(fd uintptr) { _, ferr = unix.FcntlInt(fd, unix.F_BARRIERFSYNC, 0) }); err != nil || ferr != nil {
		return f.Sync()
	}
	return nil
}
