package image

import (
	"os"

	"golang.org/x/sys/unix"
)

// syncFile writes f's data to the disk before it replaces another file. On
// macOS, os.File.Sync waits for the drive to empty its cache too
// (F_FULLFSYNC), which takes milliseconds; plain fsync is enough for the
// rename to be atomic, as SQLite does by default.
func syncFile(f *os.File) error { return unix.Fsync(int(f.Fd())) }
