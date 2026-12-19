package vfs

import (
	"encoding/binary"
	"os"

	"golang.org/x/sys/windows"
)

// punchHost makes a range of a host file zeros without keeping space for it.
func punchHost(f *os.File, off, n int64) error {
	const (
		fsctlSetSparse   = 0x900C4
		fsctlSetZeroData = 0x980C8
	)
	h := windows.Handle(f.Fd())
	var got uint32
	// Only in a sparse file are the zeros a hole.
	if err := windows.DeviceIoControl(h, fsctlSetSparse, nil, 0, nil, 0, &got, nil); err != nil {
		return err
	}
	var b [16]byte // FILE_ZERO_DATA_INFORMATION
	binary.LittleEndian.PutUint64(b[0:], uint64(off))
	binary.LittleEndian.PutUint64(b[8:], uint64(off+n))
	return windows.DeviceIoControl(h, fsctlSetZeroData, &b[0], uint32(len(b)), nil, 0, &got, nil)
}
