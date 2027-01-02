//go:build darwin || linux

package vm

import (
	"syscall"
	"unsafe"
)

const hostResidency = true

// hostResident returns mincore's vector for [addr, addr+size), a byte per
// page of the host whose low bit says it is resident; nil if it failed.
func hostResident(addr unsafe.Pointer, size uint64) []byte {
	vec := make([]byte, size/uint64(hostPage))
	if _, _, e := syscall.Syscall(syscall.SYS_MINCORE, uintptr(addr), uintptr(size), uintptr(unsafe.Pointer(&vec[0]))); e != 0 {
		return nil
	}
	return vec
}
