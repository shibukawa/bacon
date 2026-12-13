package image

import (
	"os"
	"syscall"
	"unsafe"
)

var procNtFlushBuffersFileEx = syscall.NewLazyDLL("ntdll.dll").NewProc("NtFlushBuffersFileEx")

// flushNoSync is FLUSH_FLAGS_NO_SYNC.
const flushNoSync = 0x2

// syncFile writes f's data to the disk before it replaces another file.
// FlushFileBuffers (os.File.Sync) also waits for the drive to empty its cache,
// about a millisecond; writing the data to the drive is enough for the rename
// to be atomic, as on macOS (sync_darwin.go). File systems without
// FLUSH_FLAGS_NO_SYNC get the full flush.
func syncFile(f *os.File) error {
	if procNtFlushBuffersFileEx.Find() == nil {
		var iosb [2]uintptr // IO_STATUS_BLOCK
		r, _, _ := procNtFlushBuffersFileEx.Call(f.Fd(), flushNoSync, 0, 0, uintptr(unsafe.Pointer(&iosb[0])))
		if r == 0 {
			return nil
		}
	}
	return f.Sync()
}
