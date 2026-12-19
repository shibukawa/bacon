package winstub

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Context is the ARM64 CONTEXT. GetThreadContext wants it 16-byte aligned:
// use NewContext.
type Context struct {
	Flags uint32
	Cpsr  uint32
	X     [31]uint64 // x0..x28, fp, lr
	Sp    uint64
	Pc    uint64
	V     [32][2]uint64
	Fpcr  uint32
	Fpsr  uint32
	Bcr   [8]uint32
	Bvr   [8]uint64
	Wcr   [2]uint32
	Wvr   [2]uint64
}

// What a context holds (ContextFlags). Integer does not include x18:
// CtxX18 does.
const (
	ctxARM64   = 0x00400000
	CtxControl = ctxARM64 | 0x1 // sp, pc, cpsr, fp, lr
	CtxInteger = ctxARM64 | 0x2 // x0..x17, x19..x28
	CtxFloat   = ctxARM64 | 0x4 // v, fpcr, fpsr
	CtxX18     = ctxARM64 | 0x10
	CtxAll     = CtxControl | CtxInteger | CtxFloat | CtxX18
)

var _ = [1]int{}[unsafe.Offsetof(Context{}.V)-272]
var _ = [1]int{}[unsafe.Sizeof(Context{})-912]

// NewContext returns an aligned context.
func NewContext() *Context {
	b := make([]byte, unsafe.Sizeof(Context{})+15)
	p := unsafe.Pointer(&b[0])
	p = unsafe.Add(p, (16-uintptr(p)&15)&15)
	return (*Context)(p)
}

// GetContext reads the parts of thread's state that c.Flags asks for.
func GetContext(thread windows.Handle, c *Context, flags uint32) error {
	c.Flags = flags
	r, _, e := procGetThreadContext.Call(uintptr(thread), uintptr(unsafe.Pointer(c)))
	if r == 0 {
		return fmt.Errorf("GetThreadContext: %w", e)
	}
	return nil
}

// SetContext writes the parts of thread's state that flags names.
func SetContext(thread windows.Handle, c *Context, flags uint32) error {
	c.Flags = flags
	r, _, e := procSetThreadContext.Call(uintptr(thread), uintptr(unsafe.Pointer(c)))
	if r == 0 {
		return fmt.Errorf("SetThreadContext: %w", e)
	}
	return nil
}

// SyscallNumber returns the system call number of an ntdll function, which
// on ARM64 begins with svc #n.
func SyscallNumber(name string) (uint16, error) {
	p := ntdll.NewProc(name)
	if err := p.Find(); err != nil {
		return 0, err
	}
	a := p.Addr()
	w := **(**uint32)(unsafe.Pointer(&a))
	if w&0xFFE0001F != 0xD4000001 {
		return 0, fmt.Errorf("winstub: %s begins with %#08x, not svc", name, w)
	}
	return uint16(w >> 5), nil
}
