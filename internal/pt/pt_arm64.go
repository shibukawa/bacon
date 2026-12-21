//go:build arm64

// Package pt selects the page table implementation of the target
// architecture for the address space code.
package pt

import a "github.com/shibukawa/bacon/internal/arm64"

type (
	Tables = a.Tables
	Memory = a.Memory
	Prot   = a.Prot
)

const (
	PageSize  = a.PageSize
	PageShift = a.PageShift
	PageMask  = a.PageMask
	ProtRead  = a.ProtRead
	ProtWrite = a.ProtWrite
	ProtExec  = a.ProtExec
	SwCOW     = a.SwCOW
	SwShared  = a.SwShared

	// Memory types of pages: all pages are normal memory on arm64 for now
	// (Hypervisor.framework makes the GPU's memory coherent).
	MemWB   = 0
	MemWC   = 0
	MemUC   = 0
	MemMask = 0

	// User address space layout.
	UserTop  = 0x0001_0000_0000_0000 // 48-bit
	StackTop = 0x0000_FFFF_FFFF_0000
	MmapTop  = 0x0000_FFFF_F000_0000
	PIEBase  = 0x0000_AAAA_AAAA_0000
)

var (
	New          = a.New
	Attach       = a.Attach
	PTE          = a.PTE
	OA           = a.OA
	Present      = a.Present
	Writable     = a.Writable
	Readable     = a.Readable
	MakeReadOnly = a.MakeReadOnly
)

// Valid reports whether user code can access the page at all.
func Valid(d uint64) bool { return d&1 != 0 }

// RootValue is the TTBR0_EL1 value: table address with the ASID on top.
func RootValue(root uint64, asid uint16) uint64 { return root | uint64(asid)<<48 }

// Restricts reports whether TLBs that may hold entry old must be flushed
// when it becomes nw: on arm64, whenever it changes.
func Restricts(old, nw uint64) bool { return old != nw }

// StaleFaultFlushes is false: a fault through a stale entry is flushed by
// the fault handler.
const StaleFaultFlushes = false

// TaggedTLB is true: TLB entries are tagged with the ASID in TTBR0 (8 bits,
// TCR_EL1.AS clear), so each address space that lives needs one of its own,
// and there are 255 at most.
const TaggedTLB = true
