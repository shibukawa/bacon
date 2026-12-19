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
	Window      uint64 // kept after the executable for the backend (windower); 0 if none
	HintMin     uint64 // the lowest address a hint of mmap may give, if above the machine's (SetHeap)
}

// defaultLayout is used without ASLR (ADDR_NO_RANDOMIZE), unless the
// physical memory asks for another (layouter).
var defaultLayout = Layout{PIEBase: pt.PIEBase, MmapTop: pt.MmapTop, StackTop: pt.StackTop}

// layouter is implemented by a Phys whose guest code cannot use the whole
// address space well (see vm.PhysMem.Layout): new address spaces put their
// stack, mmap and executables where it says.
type layouter interface {
	Layout() (pieBase, mmapTop, stackTop uint64, ok bool)
}

// fixedLayout is the layout of new address spaces for phys.
func fixedLayout(phys Phys) Layout {
	if l, ok := phys.(layouter); ok {
		if pie, mmap, stack, ok := l.Layout(); ok {
			return Layout{PIEBase: pie, MmapTop: mmap, StackTop: stack}
		}
	}
	return defaultLayout
}

// Ranges of the random offsets, as on x86_64 Linux. bacon uses them on arm64 too.
const (
	mmapRandom  = 1 << 40 // PIE base and mmap base
	stackRandom = 1 << 34
	brkRandom   = 32 << 20
	stackJitter = 8 << 10 // keeps 16-byte alignment

	// trampolineOffset places the sigreturn page just above the stack.
	trampolineOffset = 0x8000
)

func randomLayout(fixed Layout) Layout {
	var b [5 * 8]byte
	rand.Read(b[:])
	// Every limit and alignment is a power of two, so masking is unbiased.
	rnd := func(i int, limit, align uint64) uint64 {
		return binary.LittleEndian.Uint64(b[i*8:]) & (limit - 1) &^ (align - 1)
	}
	l := fixed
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
	as.layout = randomLayout(fixedLayout(as.phys))
	as.mu.Unlock()
}

// windower is implemented by a Phys whose backend keeps code of its own
// near the program, within reach of its branches (vm's stub windows): for an
// executable that ends at end, it gives the range to keep just after it,
// where the heap would begin (size 0: none).
type windower interface {
	WindowAfter(end uint64) (addr, size uint64)
}

// Window is the range that the backend keeps after the executable
// (windower), or 0.
func (as *AddressSpace) Window() uint64 { return as.layout.Window }

// PIEBase implements loader.AddressSpace.
func (as *AddressSpace) PIEBase() uint64 { return as.layout.PIEBase }

// MmapTop is the top of the range where mmap picks addresses. Nothing is
// put just above it but the stack, far above: the stub backend keeps code
// of its own there (vm's stub windows).
func (as *AddressSpace) MmapTop() uint64 { return as.layout.MmapTop }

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
