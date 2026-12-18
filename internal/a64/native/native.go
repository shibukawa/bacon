//go:build arm64 && (darwin || linux)

// Package native runs AArch64 instructions on the host CPU, to check the
// interpreter against it (tests only).
package native

import (
	"syscall"
	"unsafe"
)

// State is the register state an instruction sequence runs with. X18 and
// X27-X30 belong to the harness (and the platform) and must not be used.
type State struct {
	code uintptr // for the harness
	X    [27]uint64
	NZCV uint64
	FPCR uint64
	FPSR uint64
	V    [32][2]uint64
}

//go:noescape
func run(st *State)

//go:noescape
func flushICache(addr, n uintptr)

// Runner executes code on the host.
type Runner struct {
	page []byte
}

func NewRunner() (*Runner, error) {
	p, err := syscall.Mmap(-1, 0, 16384, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		return nil, err
	}
	return &Runner{page: p}, nil
}

// Run executes the instructions (followed by a return) with st.
func (r *Runner) Run(insns []uint32, st *State) error {
	if err := syscall.Mprotect(r.page, syscall.PROT_READ|syscall.PROT_WRITE); err != nil {
		return err
	}
	for i, w := range insns {
		*(*uint32)(unsafe.Pointer(&r.page[4*i])) = w
	}
	*(*uint32)(unsafe.Pointer(&r.page[4*len(insns)])) = 0xD65F03C0 // ret
	if err := syscall.Mprotect(r.page, syscall.PROT_READ|syscall.PROT_EXEC); err != nil {
		return err
	}
	flushICache(uintptr(unsafe.Pointer(&r.page[0])), uintptr(4*len(insns)+4))
	st.code = uintptr(unsafe.Pointer(&r.page[0]))
	run(st)
	return nil
}

// Addr is where Run places the instructions.
func (r *Runner) Addr() uint64 { return uint64(uintptr(unsafe.Pointer(&r.page[0]))) }
