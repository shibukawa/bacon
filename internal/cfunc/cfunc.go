//go:build darwin && arm64

// Package cfunc calls functions of macOS libraries without cgo, so that bacon
// builds without a C compiler and from other systems.
package cfunc

import (
	"fmt"
	"sync/atomic"
	"syscall"

	"github.com/ebitengine/purego"
)

// Func is a C function that takes and returns integers and pointers.
type Func struct {
	lib, name string
	addr      atomic.Uintptr
}

// New names a function of the library at path lib, or of libSystem if lib is
// empty. Nothing is loaded before the first use.
func New(lib, name string) *Func { return &Func{lib: lib, name: name} }

// Find returns the function's address. It loads the library if needed.
func (f *Func) Find() (uintptr, error) {
	if a := f.addr.Load(); a != 0 {
		return a, nil
	}
	h := uintptr(purego.RTLD_DEFAULT)
	if f.lib != "" {
		var err error
		if h, err = purego.Dlopen(f.lib, purego.RTLD_NOW|purego.RTLD_GLOBAL); err != nil {
			return 0, err
		}
	}
	a, err := purego.Dlsym(h, f.name)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", f.name, err)
	}
	f.addr.Store(a)
	return a, nil
}

// Addr is Find for a function that every supported macOS has.
func (f *Func) Addr() uintptr {
	a, err := f.Find()
	if err != nil {
		panic("cfunc: " + err.Error())
	}
	return a
}

// Call calls the function. A result narrower than 64 bits has garbage above
// it, so the caller must convert r to the C type's width first. errno only
// means something if r says that the call failed.
//
// Pointers are passed as uintptr(unsafe.Pointer(p)) in the call itself, as
// for syscall.Syscall.
//
//go:uintptrescapes
func (f *Func) Call(args ...uintptr) (r uintptr, errno syscall.Errno) {
	r, _, e := purego.SyscallN(f.Addr(), args...)
	// purego loads errno, a C int, as 64 bits, so the upper half is garbage.
	return r, syscall.Errno(uint32(e))
}

// CallVariadic calls a function declared as f(a, b, ...) with one variable
// argument. Apple's arm64 ABI passes those on the stack, unlike the standard
// one, so the argument registers are filled up first.
//
//go:uintptrescapes
func (f *Func) CallVariadic(a, b, arg uintptr) (r uintptr, errno syscall.Errno) {
	return f.Call(a, b, 0, 0, 0, 0, 0, 0, arg)
}
