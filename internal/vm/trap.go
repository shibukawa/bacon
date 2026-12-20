package vm

import (
	"errors"

	"github.com/shibukawa/bacon/internal/pcache"
)

// TrapKind classifies why a guest thread stopped.
type TrapKind int

const (
	TrapSyscall    TrapKind = iota // Linux system call
	TrapPageFault                  // access to Addr (Write/Exec) that may be fixable
	TrapSegv                       // access that can never succeed (SIGSEGV, SEGV_MAPERR)
	TrapAlignment                  // SIGBUS
	TrapIllegal                    // SIGILL
	TrapBreakpoint                 // SIGTRAP
	TrapFPE                        // SIGFPE
	TrapUnknown                    // anything else (treated as SIGILL)
)

// Trap describes one stop of a guest thread in architecture-neutral terms.
type Trap struct {
	Kind  TrapKind
	Nr    uint64    // system call number
	Args  [6]uint64 // system call arguments
	PC    uint64    // user PC of the trapping instruction
	Addr  uint64    // fault address
	Write bool
	Exec  bool
	Code  int32 // si_code when the kind alone does not determine it, else 0

	arch archTrap
}

// TLBLog says which ranges of an address space changed after a TLB
// generation (mm.AddressSpace.Invalidated). A backend whose flushes are
// costly can flush just those; false means everything.
type TLBLog interface {
	Invalidated(since uint64, fn func(start, end uint64)) bool
}

// ErrCanceled is returned when the run was canceled (signal delivery etc).
var ErrCanceled = errors.New("vcpu canceled")

type Config struct {
	RAM  uint64 // bytes
	VCPU uint32
	// Shared is the cross-container page cache to map (nil: none).
	Shared *pcache.Cache
	// NoAVX hides AVX from an x86-64 guest, as on a host without it.
	NoAVX bool
	// XlateCache is a directory to keep translations of programs in (the
	// stub backend's; "": none).
	XlateCache string
}

const RAMBase = 0x4000_0000

// Info describes the trap in the architecture's terms, for tracing. It is
// formatted when asked: decode runs for every system call.
func (t *Trap) Info() string { return t.arch.info() }
