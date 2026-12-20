package vfs

import (
	"os"

	"golang.org/x/sys/unix"
)

// writebackHost starts writing a range of a host file to disk, without
// waiting for it (sync_file_range with SYNC_FILE_RANGE_WRITE).
func writebackHost(f *os.File, off, n int64) {
	unix.SyncFileRange(int(f.Fd()), off, n, unix.SYNC_FILE_RANGE_WRITE)
}
