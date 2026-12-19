// Package a64 interprets AArch64 code at EL0, one instruction at a time.
//
// It is a backend of last resort: for hosts that can run neither a
// hypervisor nor guest code natively (see docs/macos-without-hvf.md). It
// knows nothing of page tables or the Linux kernel. A Bus translates
// virtual addresses; Run executes until something the EL0 program cannot
// do itself (a system call, a fault, an undefined instruction) and reports
// it as an Exception, as the hardware would take an exception to EL1.
//
// Only the features that CPUs since ARMv8.0 have, plus the ones Features
// lists, are implemented. The guest learns which through HWCAP.
package a64

import (
	"sync/atomic"
	"unsafe"
)

// PageSize is the translation granule.
const PageSize = 4096

// Perm is what EL0 may do with a page.
type Perm uint8

const (
	PermRead Perm = 1 << iota
	PermWrite
	PermExec
)

// Bus translates virtual addresses for the CPU.
type Bus interface {
	// Walk translates the page holding va. It returns the host memory of
	// the page (PageSize bytes) and what EL0 may do with it, or a fault
	// status code (ESR_ELx.FSC: translation, access flag) if the page is
	// not mapped. Pages without any permission count as unmapped.
	Walk(va uint64) (page unsafe.Pointer, perm Perm, fsc uint32)
}

// Fault status codes (level 3).
const (
	FSCTranslation = 0x07
	FSCAccessFlag  = 0x0B
	FSCPermission  = 0x0F
	FSCAlignment   = 0x21
	fscLevel0      = 0x04 // translation fault, level 0
)

// ExcKind says why Run returned.
type ExcKind int

const (
	ExcCanceled  ExcKind = iota // Cancel; PC is the next instruction
	ExcSVC                      // Imm; PC is the svc
	ExcBRK                      // Imm
	ExcUndefined                // Insn could not be executed
	ExcDataAbort                // Addr, Write, FSC
	ExcInstAbort                // Addr (= PC), FSC
	ExcPCAlign                  // Addr (= PC)
	ExcSPAlign                  // SP was not 16-byte aligned for an access
	ExcSysReg                   // Insn: an MRS/MSR of a register EL0 may not use
	ExcReached                  // RunOutside: PC entered the range
)

// Exception describes what stopped the CPU. Except for ExcCanceled, PC is
// the instruction that took it, and the CPU state is as before it.
type Exception struct {
	Kind  ExcKind
	Imm   uint16
	Insn  uint32
	Addr  uint64
	Write bool
	CM    bool // data abort from cache maintenance
	FSC   uint32
}

// Features selects the optional instructions the CPU executes. The others
// are undefined.
type Features struct {
	LSE     bool // FEAT_LSE atomics
	CRC32   bool
	RCPC    bool // LDAPR
	AES     bool // AESE, AESD, AESMC, AESIMC and PMULL{2} .1Q (FEAT_PMULL)
	SHA1    bool
	SHA2    bool // SHA256
	SHA512  bool
	SHA3    bool // EOR3, RAX1, XAR, BCAX
	FP16    bool // half-precision arithmetic, scalar and vector
	FHM     bool // FMLAL, FMLSL (needs FP16)
	RDM     bool // SQRDMLAH, SQRDMLSH
	DotProd bool // SDOT, UDOT
}

// tlbSize is the number of entries of the direct-mapped TLB.
const tlbSize = 256

type tlbEntry struct {
	tag  uint64 // va>>12 | 1 (so that 0 is never a tag)
	page unsafe.Pointer
	perm Perm
}

// CPU is one EL0 thread context.
type CPU struct {
	X     [32]uint64 // X[31] is always zero (XZR); SP is separate
	SP    uint64
	PC    uint64
	NZCV  uint64 // bits 31:28, as in the NZCV register
	V     [32][2]uint64
	FPCR  uint64
	FPSR  uint64
	TPIDR uint64 // TPIDR_EL0
	// TPIDRRO is TPIDRRO_EL0, readable but not writable at EL0.
	TPIDRRO uint64

	Bus  Bus
	Feat Features
	// Counter returns CNTVCT_EL0 (and CNTPCT_EL0), Freq CNTFRQ_EL0.
	Counter func() uint64
	Freq    uint64
	// MIDR is returned for reads of MIDR_EL1 (other ID registers read 0).
	MIDR uint64

	exc    Exception
	cancel atomic.Bool
	tlb    [tlbSize]tlbEntry

	// The page instructions are fetched from, while PC stays in it.
	fetchVPN  uint64
	fetchPage unsafe.Pointer // nil: none

	// The exclusive monitor (LDXR/STXR).
	exclAddr  uint64
	exclSize  int
	exclVal   [2]uint64
	exclValid bool
}

// Cancel makes Run return ExcCanceled soon. It may be called from any
// goroutine; a cancel while Run is not running makes the next Run return
// at once.
func (c *CPU) Cancel() { c.cancel.Store(true) }

// TakeCancel reports whether Cancel was called since the last Run (or
// TakeCancel), and clears the request.
func (c *CPU) TakeCancel() bool { return c.cancel.Swap(false) }

// CancelPending reports whether a cancel waits to be taken.
func (c *CPU) CancelPending() bool { return c.cancel.Load() }

// Flush forgets all cached translations (TLB maintenance, a new TTBR0).
func (c *CPU) Flush() {
	c.tlb = [tlbSize]tlbEntry{}
	c.fetchPage = nil
}

// ClearExclusive clears the exclusive monitor (an exception return does).
func (c *CPU) ClearExclusive() { c.exclValid = false }

// checkEvery is how many instructions run between looks at Cancel.
const checkEvery = 1024

// Run executes instructions until an exception.
func (c *CPU) Run() *Exception {
	if c.cancel.Swap(false) {
		c.exc = Exception{Kind: ExcCanceled}
		return &c.exc
	}
	n := checkEvery
	for {
		if n--; n == 0 {
			n = checkEvery
			if c.cancel.Swap(false) {
				c.exc = Exception{Kind: ExcCanceled}
				return &c.exc
			}
		}
		insn, ok := c.fetch()
		if !ok {
			return &c.exc
		}
		if !c.step(insn) {
			return &c.exc
		}
	}
}

// RunOutside is Run, but also stops (ExcReached) before an instruction
// in [lo, hi): for a caller that runs code there by other means.
func (c *CPU) RunOutside(lo, hi uint64) *Exception {
	n := checkEvery
	for {
		if c.PC >= lo && c.PC < hi {
			c.exc = Exception{Kind: ExcReached}
			return &c.exc
		}
		if n--; n == 0 {
			n = checkEvery
			if c.cancel.Swap(false) {
				c.exc = Exception{Kind: ExcCanceled}
				return &c.exc
			}
		}
		insn, ok := c.fetch()
		if !ok {
			return &c.exc
		}
		if !c.step(insn) {
			return &c.exc
		}
	}
}

// RunWithin is Run, but also stops (ExcReached) before an instruction
// outside [lo, hi): for a caller that runs code elsewhere by other means.
func (c *CPU) RunWithin(lo, hi uint64) *Exception {
	n := checkEvery
	for {
		if c.PC < lo || c.PC >= hi {
			c.exc = Exception{Kind: ExcReached}
			return &c.exc
		}
		if n--; n == 0 {
			n = checkEvery
			if c.cancel.Swap(false) {
				c.exc = Exception{Kind: ExcCanceled}
				return &c.exc
			}
		}
		insn, ok := c.fetch()
		if !ok {
			return &c.exc
		}
		if !c.step(insn) {
			return &c.exc
		}
	}
}

// Step executes one instruction; it returns the exception, if any.
func (c *CPU) Step() *Exception {
	insn, ok := c.fetch()
	if !ok || !c.step(insn) {
		return &c.exc
	}
	return nil
}

func (c *CPU) fetch() (uint32, bool) {
	pc := c.PC
	if pc>>12 == c.fetchVPN && c.fetchPage != nil && pc&3 == 0 {
		return *(*uint32)(unsafe.Add(c.fetchPage, pc&(PageSize-1))), true
	}
	if pc&3 != 0 {
		c.exc = Exception{Kind: ExcPCAlign, Addr: pc}
		return 0, false
	}
	p, ok := c.translate(pc, PermExec)
	if !ok {
		c.exc = Exception{Kind: ExcInstAbort, Addr: pc, FSC: c.exc.FSC}
		return 0, false
	}
	c.fetchVPN, c.fetchPage = pc>>12, unsafe.Add(p, -int(pc&(PageSize-1)))
	return *(*uint32)(p), true
}

// translate returns the host address of va for an access needing perm.
// On failure it fills c.exc with a data abort for va.
func (c *CPU) translate(va uint64, perm Perm) (unsafe.Pointer, bool) {
	vpn := va >> 12
	e := &c.tlb[vpn%tlbSize]
	if e.tag == vpn<<1|1 && e.perm&perm == perm {
		return unsafe.Add(e.page, va&(PageSize-1)), true
	}
	// A miss, or not enough permission in the cached entry: ask again,
	// since the tables may have been changed since without a flush (a
	// page made writable after a copy on write, say).
	if va>>48 != 0 {
		c.exc = Exception{Kind: ExcDataAbort, Addr: va, FSC: fscLevel0, Write: perm == PermWrite}
		return nil, false
	}
	page, have, fsc := c.Bus.Walk(va)
	if fsc != 0 || page == nil {
		if fsc == 0 {
			fsc = FSCTranslation
		}
		c.exc = Exception{Kind: ExcDataAbort, Addr: va, FSC: fsc, Write: perm == PermWrite}
		return nil, false
	}
	*e = tlbEntry{tag: vpn<<1 | 1, page: page, perm: have}
	if have&perm != perm {
		c.exc = Exception{Kind: ExcDataAbort, Addr: va, FSC: FSCPermission, Write: perm == PermWrite}
		return nil, false
	}
	return unsafe.Add(page, va&(PageSize-1)), true
}

// access returns the host address of [va, va+size) if it lies in one page,
// or nil, true if it crosses a page boundary (use the byte-wise path).
func (c *CPU) access(va uint64, size int, perm Perm) (unsafe.Pointer, bool) {
	if va&(PageSize-1)+uint64(size) > PageSize {
		// Check both pages, so that a fault reports the right one.
		if _, ok := c.translate(va, perm); !ok {
			return nil, false
		}
		if _, ok := c.translate((va+uint64(size)-1)&^(PageSize-1), perm); !ok {
			return nil, false
		}
		return nil, true
	}
	return c.translate(va, perm)
}

// load reads size (1, 2, 4, 8) bytes, zero-extended.
func (c *CPU) load(va uint64, size int) (uint64, bool) {
	p, ok := c.access(va, size, PermRead)
	if !ok {
		return 0, false
	}
	if p == nil {
		var v uint64
		for i := 0; i < size; i++ {
			q, _ := c.translate(va+uint64(i), PermRead)
			v |= uint64(*(*byte)(q)) << (8 * i)
		}
		return v, true
	}
	switch size {
	case 1:
		return uint64(*(*uint8)(p)), true
	case 2:
		return uint64(*(*uint16)(p)), true
	case 4:
		return uint64(*(*uint32)(p)), true
	default:
		return *(*uint64)(p), true
	}
}

// store writes the low size bytes of v.
func (c *CPU) store(va uint64, size int, v uint64) bool {
	p, ok := c.access(va, size, PermWrite)
	if !ok {
		return false
	}
	if p == nil {
		for i := 0; i < size; i++ {
			q, _ := c.translate(va+uint64(i), PermWrite)
			*(*byte)(q) = byte(v >> (8 * i))
		}
		return true
	}
	switch size {
	case 1:
		*(*uint8)(p) = uint8(v)
	case 2:
		*(*uint16)(p) = uint16(v)
	case 4:
		*(*uint32)(p) = uint32(v)
	default:
		*(*uint64)(p) = v
	}
	return true
}

// load128 reads 16 bytes (low, high).
func (c *CPU) load128(va uint64) (lo, hi uint64, ok bool) {
	// Check the whole range first, so that a fault leaves nothing half done.
	if _, ok := c.access(va, 16, PermRead); !ok {
		return 0, 0, false
	}
	lo, _ = c.load(va, 8)
	hi, _ = c.load(va+8, 8)
	return lo, hi, true
}

func (c *CPU) store128(va, lo, hi uint64) bool {
	if _, ok := c.access(va, 16, PermWrite); !ok {
		return false
	}
	c.store(va, 8, lo)
	c.store(va+8, 8, hi)
	return true
}

// checkWrite makes sure [va, va+size) can be written, before any of it is.
func (c *CPU) checkWrite(va uint64, size int) bool {
	_, ok := c.access(va, size, PermWrite)
	return ok
}

func (c *CPU) checkRead(va uint64, size int) bool {
	_, ok := c.access(va, size, PermRead)
	return ok
}

// undefined makes the instruction undefined.
func (c *CPU) undefined(insn uint32) bool {
	c.exc = Exception{Kind: ExcUndefined, Insn: insn}
	return false
}

// alignFault reports an alignment fault for an access to va.
func (c *CPU) alignFault(va uint64, write bool) bool {
	c.exc = Exception{Kind: ExcDataAbort, Addr: va, FSC: FSCAlignment, Write: write}
	return false
}

// spAlign reports SP not being aligned for an access based on it.
func (c *CPU) spAlign() bool {
	c.exc = Exception{Kind: ExcSPAlign, Addr: c.SP}
	return false
}
