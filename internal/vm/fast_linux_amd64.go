package vm

// The fast path of system calls on KVM: a few system calls that need
// nothing of the host but values it keeps up to date are answered in the
// guest, by the stub, without leaving the VM (fast_linux_amd64.s). Leaving
// it costs several microseconds where the CPU flushes branch predictors on
// a VM exit, and a shell that runs a command makes some ten of them.
//
// The SYSCALL entry (LSTAR) is the fast path. It switches GS to the VP's
// area (MSR_KERNEL_GS_BASE, SWAPGS), which is in the stub's half of the
// address space, out of the guest's reach. The host writes the thread's
// identity, signal mask and pending signals there before each Run
// (VCPU.Fast) and takes the mask and set_tid_address back after it. What
// the fast path does not do goes to the stub's entry that reports to the
// host, as before.
//
// rt_sigprocmask reads and writes user memory, in ring 0. Pointers are
// checked to be below the user's top (no #GP); a page fault there, on a
// page that is not mapped (yet), arrives on an interrupt stack (IST1, as
// all page faults), and the host makes the system call go the slow way
// from its start (fastFixup): the fast path changes nothing until both
// accesses are done.

import (
	"encoding/binary"
	"errors"
	"sync"
	"unsafe"

	"github.com/shibukawa/bacon/internal/amd64"
	"github.com/shibukawa/bacon/internal/kvm"
)

// The per-VP area, at fastOff in the VP's first page (the TSS is at 0, the
// GDT at gdtOff), and what the assembly calls it.
const (
	fastOff     = 0xC00
	fastEnabled = 0
	fastPID     = 8
	fastTID     = 16
	fastUID     = 24
	fastEUID    = 32
	fastGID     = 40
	fastEGID    = 48
	fastMask    = 56
	fastPending = 64
	fastTIDAddr = 72
	fastTIDSet  = 80
	fastSaveRAX = 88
	fastSaveR8  = 112
	fastSaveR9  = 120
	fastSize    = 128
)

// fastCodeOff is where the fast path is in the stub's code page.
const fastCodeOff = 0x600

const (
	msrFSBase       = 0xC000_0100
	msrGSBase       = 0xC000_0101
	msrKernelGSBase = 0xC000_0102
	msrPAT          = 0x277
)

func fastVA(i uint32) uint64 { return vpVA(i) + fastOff }

func fastCode()
func fastCodePC() unsafe.Pointer

type fastLayout struct {
	code         []byte
	entry        int // of the code, at its start
	jmp          int // the rel32 of the jump to the slow entry
	user, userTo int // the instructions that touch user memory
}

var fastEntry = sync.OnceValues(func() (fastLayout, error) {
	code := unsafe.Slice((*byte)(fastCodePC()), 2048)
	var l fastLayout
	found := map[uint32]int{}
	for i := 0; i+8 <= len(code); i++ {
		if code[i] != 0x0F || code[i+1] != 0x1F || code[i+2] != 0x84 || code[i+3] != 0 {
			continue
		}
		id := binary.LittleEndian.Uint32(code[i+4:])
		if id>>16 != 0xFA57 {
			continue
		}
		if id == 0xFA57FFFF {
			l.code = code[:i]
			break
		}
		found[id] = i + 8
	}
	if l.code == nil || len(found) != 4 || code[found[0xFA570002]] != 0xE9 {
		return l, errors.New("vm: the fast system call path is not as expected")
	}
	l.entry, l.jmp = found[0xFA570001], found[0xFA570002]+1
	l.user, l.userTo = found[0xFA570003], found[0xFA570004]
	return l, nil
})

// fastStub puts the fast path into the stub's code page and makes page
// faults arrive on IST1 (the TSS's IST1 is RSP0, so that the frame of a
// user's fault is where it always was). It returns the SYSCALL entry.
func fastStub(code, idt []byte) (uint64, error) {
	l, err := fastEntry()
	if err != nil {
		return 0, err
	}
	if fastCodeOff+len(l.code) > len(code) || amd64.StubEntry(amd64.SyscallPort+1) > fastCodeOff {
		return 0, errors.New("vm: the fast system call path does not fit")
	}
	b := code[fastCodeOff : fastCodeOff+len(l.code)]
	copy(b, l.code)
	rel := int64(amd64.StubEntry(amd64.SyscallPort)) - int64(fastCodeOff+l.jmp+4)
	binary.LittleEndian.PutUint32(b[l.jmp:], uint32(int32(rel)))
	idt[14*16+4] = 1 // IST1
	return stubVA + fastCodeOff + uint64(l.entry), nil
}

// fastTSS makes IST1 of a VP's TSS its RSP0.
func fastTSS(tss []byte, rsp0 uint64) {
	binary.LittleEndian.PutUint64(tss[0x24:], rsp0)
}

// inFast reports whether rip is in the fast path, and whether in the
// instructions that touch user memory.
func inFast(rip uint64) (in, user bool) {
	l, err := fastEntry()
	if err != nil || rip < stubVA+fastCodeOff || rip >= stubVA+fastCodeOff+uint64(len(l.code)) {
		return false, false
	}
	off := int(rip - stubVA - fastCodeOff)
	return true, off >= l.user && off < l.userTo
}

// Fast is a VP's area for the fast path, or nil (without KVM).
type Fast struct{ b []byte }

func (v *VCPU) Fast() *Fast {
	if v.fast == nil {
		return nil
	}
	return &Fast{v.fast}
}

// FastIDs are what the fast path answers getpid() and its kin with.
type FastIDs struct {
	PID, TID, UID, EUID, GID, EGID uint64
}

// Set enables the fast path (or not) for the next Run, with the thread's
// identity, its signal mask and the signals pending for it.
func (f *Fast) Set(on bool, ids FastIDs, mask, pending uint64) {
	le := binary.LittleEndian
	b := f.b
	en := uint64(0)
	if on {
		en = 1
	}
	le.PutUint64(b[fastEnabled:], en)
	le.PutUint64(b[fastPID:], ids.PID)
	le.PutUint64(b[fastTID:], ids.TID)
	le.PutUint64(b[fastUID:], ids.UID)
	le.PutUint64(b[fastEUID:], ids.EUID)
	le.PutUint64(b[fastGID:], ids.GID)
	le.PutUint64(b[fastEGID:], ids.EGID)
	le.PutUint64(b[fastMask:], mask)
	le.PutUint64(b[fastPending:], pending)
}

// Mask returns the signal mask as the fast path left it.
func (f *Fast) Mask() uint64 { return binary.LittleEndian.Uint64(f.b[fastMask:]) }

// TIDAddress returns the address of a set_tid_address that the fast path
// answered, once.
func (f *Fast) TIDAddress() (uint64, bool) {
	le := binary.LittleEndian
	if le.Uint64(f.b[fastTIDSet:]) == 0 {
		return 0, false
	}
	le.PutUint64(f.b[fastTIDSet:], 0)
	return le.Uint64(f.b[fastTIDAddr:]), true
}

// fastFixup turns a page fault in the fast path's user accesses into the
// system call it was in, as the slow entry would have reported it: the
// registers that the fast path changed go back, and so does GS.
func (v *VCPU) fastFixup() error {
	le := binary.LittleEndian
	g := v.c.Regs()
	g.RAX = le.Uint64(v.fast[fastSaveRAX:])
	g.R8 = le.Uint64(v.fast[fastSaveR8:])
	g.R9 = le.Uint64(v.fast[fastSaveR9:])
	g.RSP = v.frame(amd64.FrameRSP) // the user's: IST1 holds the frame
	msrs, err := v.c.GetMSRs(msrKernelGSBase)
	if err != nil {
		return err
	}
	var s kvm.Sregs
	if err := v.c.GetSregs(&s); err != nil {
		return err
	}
	s.GS.Base = msrs[0] // the user's, which SWAPGS moved there
	if err := v.c.SetSregs(&s); err != nil {
		return err
	}
	return v.c.SetMSRs(map[uint32]uint64{msrKernelGSBase: fastVA(v.Index)})
}
