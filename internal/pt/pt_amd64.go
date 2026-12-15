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
