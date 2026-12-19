//go:build arm64

package native

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

func newPage(n int) ([]byte, error) {
	p, err := windows.VirtualAlloc(0, uintptr(n), windows.MEM_COMMIT|windows.MEM_RESERVE, windows.PAGE_READWRITE)
	if err != nil {
		return nil, err
	}
	return unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&p))), n), nil
}

func protect(p []byte, prot uint32) error {
	var old uint32
	return windows.VirtualProtect(uintptr(unsafe.Pointer(&p[0])), uintptr(len(p)), prot, &old)
}

func writable(p []byte) error { return protect(p, windows.PAGE_READWRITE) }

var flushInstructionCache = windows.NewLazySystemDLL("kernel32.dll").NewProc("FlushInstructionCache")

// executable makes p executable, with code in its first n bytes.
func executable(p []byte, n int) error {
	if err := protect(p, windows.PAGE_EXECUTE_READ); err != nil {
		return err
	}
	// User mode may not use IC IVAU on Windows.
	if ok, _, err := flushInstructionCache.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&p[0])), uintptr(n)); ok == 0 {
		return err
	}
	return nil
}
