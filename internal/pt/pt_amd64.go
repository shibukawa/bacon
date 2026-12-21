//go:build amd64

// Package pt selects the page table implementation of the target
// architecture for the address space code.
package pt

import a "github.com/shibukawa/bacon/internal/amd64"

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
	MemWB     = a.MemWB
	MemWC     = a.MemWC
	MemUC     = a.MemUC
	MemMask   = a.MemMask

	// User address space layout (canonical lower half, 47-bit).
	UserTop  = 0x0000_7FFF_FFFF_F000
	StackTop = 0x0000_7FFF_FFFF_0000
	MmapTop  = 0x0000_7FFF_F000_0000
	PIEBase  = 0x0000_5555_5555_4000
)

var (
	New          = a.New
	Attach       = a.Attach
	PTE          = a.PTE
	OA           = a.OA
	Present      = a.Present
	Valid        = a.Valid
	Writable     = a.Writable
	Readable     = a.Readable
	MakeReadOnly = a.MakeReadOnly
	RootValue    = a.RootValue
)

// Restricts reports whether entry nw allows less than old does, so that
// TLBs that may hold old must be flushed. An entry that allows more needs
// no flush: a fault through the stale entry finds the new one
// (StaleFaultFlushes).
func Restricts(old, nw uint64) bool {
	return a.Readable(old) && !a.Readable(nw) || a.Writable(old) && !a.Writable(nw) ||
		a.Executable(old) && !a.Executable(nw) || a.OA(old) != a.OA(nw)
}

// StaleFaultFlushes says that a page fault removes the TLB entries of its
// address (x86): one that a stale entry caused goes away by itself.
const StaleFaultFlushes = true

// TaggedTLB is false: TLB entries are not tagged with an address space (no
// PCIDs), so the ASIDs that address spaces get mean nothing here, and there
// are as many address spaces as there is memory for.
const TaggedTLB = false
