//go:build darwin && arm64

package hvf

import (
	"runtime"
	"unsafe"

	"github.com/ebitengine/purego"
)

// call is one C call of a list: fn(a[0], a[1], a[2]) with v in the first
// vector register. fn returns an hv_return_t. callList knows the layout.
type call struct {
	fn uintptr
	a  [3]uintptr
	v  [2]uint64
}

// callListAddr is the address of callList (calls_arm64.s). Entering and
// leaving C costs more than most framework calls, and Go cannot pass vectors,
// so the calls on a vCPU are made in one go from assembly.
var callListAddr uintptr

// do makes the calls until one fails and returns its result. What the calls
// point to must be on the heap and stay reachable. args is memory for the
// arguments: passing a slice keeps SyscallN from allocating one.
func do(calls []call, args *[2]uintptr) uint32 {
	*args = [2]uintptr{uintptr(unsafe.Pointer(&calls[0])), uintptr(len(calls))}
	r, _, _ := purego.SyscallN(callListAddr, args[:]...)
	runtime.KeepAlive(calls)
	return uint32(r)
}
