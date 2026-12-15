package mm

import (
	"crypto/rand"
	"encoding/binary"

	"github.com/shibukawa/bacon/internal/pt"
)

// Layout is where the parts of a process image go. Forked address spaces
// keep their parent's layout; exec picks a new one.
type Layout struct {
	PIEBase     uint64 // position independent executables
	BrkOffset   uint64 // from the end of the executable to the heap
	MmapTop     uint64 // mmap (and the ELF interpreter) grows down from here
	StackTop    uint64 // end of the main thread's stack mapping
	StackOffset uint64 // from StackTop to the first byte used
}

// fixedLayout is used without ASLR (ADDR_NO_RANDOMIZE).
var fixedLayout = Layout{PIEBase: pt.PIEBase, MmapTop: pt.MmapTop, StackTop: pt.StackTop}

// Ranges of the random offsets, as on x86_64 Linux. bacon uses them on arm64 too.
const (
	mmapRandom  = 1 << 40 // PIE base and mmap base
	stackRandom = 1 << 34
	brkRandom   = 32 << 20
	stackJitter = 8 << 10 // keeps 16-byte alignment

	// trampolineOffset places the sigreturn page just above the stack.
	trampolineOffset = 0x8000
)

func randomLayout() Layout {
	var b [5 * 8]byte
	rand.Read(b[:])
	// Every limit and alignment is a power of two, so masking is unbiased.
	rnd := func(i int, limit, align uint64) uint64 {
		return binary.LittleEndian.Uint64(b[i*8:]) & (limit - 1) &^ (align - 1)
	}
	l := fixedLayout
	l.PIEBase += rnd(0, mmapRandom, PageSize)
	l.BrkOffset = rnd(1, brkRandom, PageSize)
	l.StackTop -= rnd(2, stackRandom, PageSize)
	l.StackOffset = rnd(3, stackJitter, 16)
	// Stay below the lowest possible stack.
	l.MmapTop -= stackRandom + rnd(4, mmapRandom, PageSize)
	return l
}

// Randomize gives the (still empty) address space a random layout.
func (as *AddressSpace) Randomize() {
	as.mu.Lock()
	as.layout = randomLayout()
	as.mu.Unlock()
}

// PIEBase implements loader.AddressSpace.
func (as *AddressSpace) PIEBase() uint64 { return as.layout.PIEBase }

// TrampolineVA is where the kernel maps its rt_sigreturn trampoline (used
// when a handler is installed without SA_RESTORER).
func (as *AddressSpace) TrampolineVA() uint64 { return as.layout.StackTop + trampolineOffset }

// FindFree implements loader.AddressSpace.
func (as *AddressSpace) FindFree(length uint64) (uint64, error) {
	as.mu.Lock()
	defer as.mu.Unlock()
	addr, ok := as.findGap(pageUp(length), as.layout.MmapTop)
	if !ok {
		return 0, ErrNoMem
	}
	return addr, nil
}
