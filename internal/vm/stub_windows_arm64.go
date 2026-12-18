package vm

import (
	"encoding/binary"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/shibukawa/bacon/internal/winstub"
)

// The stub backend on Windows: guest code runs natively in processes that
// bacon debugs, without the Windows Hypervisor Platform (see
// docs/windows-without-whp.md and stub_arm64.go).

const (
	blockSize = 4096 // Windows maps views of 4 KB pages (in placeholders)
	blockMask = blockSize - 1
	winSize   = 4 << 20

	// What svc #0 becomes where no slot is in reach: a brk that Windows
	// reports as an illegal instruction (only brk #0xF000 is a breakpoint).
	insnBrkRewritten = 0xD4200000 | 0xB5C<<5
)

// The ranges of a stub's address space that are reserved for the guest
// before Windows puts anything there (winstub.StartStub): low, where
// programs that are not PIE are, and high, for the rest.
var stubRanges = []winstub.Range{{Lo: 0x10000, Hi: 0x7FFE0000}, {Lo: 4 << 40, Hi: 0x7EE0_0000_0000}}

// stubSpan bounds the ranges.
var stubSpan = [2]uint64{0x10000, 0x7EE0_0000_0000}

// sharedMem is memory that stubs map: a section.
type sharedMem = windows.Handle

// newSharedMem makes size bytes of memory to share with stubs, and maps it
// here.
func newSharedMem(size uint64) (sharedMem, []byte, error) {
	h, err := winstub.NewSection(size)
	if err != nil {
		return 0, nil, err
	}
	a, err := windows.MapViewOfFile(h, windows.FILE_MAP_READ|windows.FILE_MAP_WRITE, 0, 0, uintptr(size))
	if err != nil {
		windows.CloseHandle(h)
		return 0, nil, fmt.Errorf("MapViewOfFile(%d): %w", size, err)
	}
	return h, unsafe.Slice(*(**byte)(unsafe.Pointer(&a)), size), nil
}

func freeSharedMem(h sharedMem, b []byte) {
	windows.UnmapViewOfFile(uintptr(unsafe.Pointer(&b[0])))
	windows.CloseHandle(h)
}

// rewriteCode turns svc #0 into a breakpoint, or, with svc, into a branch
// to its slot (fastWin). TPIDR_EL0 needs nothing: Windows keeps it (but for
// NT system calls, which only the fast path makes; see fastCommon).
func rewriteCode(b []byte, svc func(off int) (uint32, bool)) {
	le := binary.LittleEndian
	for i := 0; i+4 <= len(b); i += 4 {
		if le.Uint32(b[i:]) != insnSVC0 {
			continue
		}
		if svc != nil {
			if br, ok := svc(i); ok {
				le.PutUint32(b[i:], br)
				continue
			}
		}
		le.PutUint32(b[i:], insnBrkRewritten)
	}
}
