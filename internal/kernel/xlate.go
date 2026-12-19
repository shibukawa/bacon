package kernel

import (
	"debug/elf"
	"debug/gosym"
	"encoding/binary"
	"fmt"
	"io"
	"os"

	"github.com/shibukawa/bacon/internal/mm"
)

// translator is implemented by machines that cannot run code at low
// addresses as it is (vm's stub backend on a Mac): they translate it.
// allRegs is for code that may use every register, x18 included (any but
// Go's, which leaves x18 to the translation); goRanges, with it, are Go's
// code all the same (a Go program linked with C code: cgo).
type translator interface {
	Translate(textVA uint64, text []byte, allRegs bool, goRanges [][2]uint64) (any, error)
}

// heapMover is implemented by translations after which the program's heap
// must go elsewhere (stub: where code that runs as it is, the shared
// libraries' and the translation's own, reaches it directly).
type heapMover interface {
	Heap() (brk, hintMin uint64, ok bool)
}

// translateLow has the machine translate the code of a program fixed below
// 4 GB (executables that are not PIE: Go's default for linux/arm64, C's at
// 0x400000), if the machine needs it; other programs run as they are, or
// are interpreted. Of a dynamically linked one, only the executable is
// translated: the interpreter and the shared libraries are PIE, and run as
// they are. For such a program it returns the program headers that it is
// to see (loader.StackOptions.Phdrs; nil: its own).
func (k *Kernel) translateLow(as *mm.AddressSpace, exe io.ReaderAt) (phdrs []byte) {
	tr, ok := any(k.M).(translator)
	if !ok {
		return nil
	}
	f, err := elf.NewFile(exe)
	if err != nil || f.Machine != elf.EM_AARCH64 || f.Type != elf.ET_EXEC {
		return nil
	}
	dynamic := false
	for _, ph := range f.Progs {
		if ph.Type == elf.PT_INTERP {
			dynamic = true
		}
	}
	goProg := f.Section(".go.buildinfo") != nil || f.Section(".note.go.buildid") != nil
	for _, ph := range f.Progs {
		if ph.Type != elf.PT_LOAD || ph.Flags&elf.PF_X == 0 {
			continue
		}
		if ph.Vaddr+ph.Memsz > 1<<32 || ph.Filesz == 0 {
			return nil
		}
		va, size := codeOf(f, ph)
		text := make([]byte, size)
		if _, err := ph.ReadAt(text, int64(va-ph.Vaddr)); err != nil {
			return nil
		}
		allRegs := !goProg
		var goRanges [][2]uint64
		if goProg && dynamic {
			// Go's code linked with C code, which may use x18.
			allRegs, goRanges = true, goFuncs(f)
		}
		x, err := tr.Translate(va, text, allRegs, goRanges)
		if err != nil {
			fmt.Fprintf(os.Stderr, "bacon: translate the code at %#x: %v\n", va, err)
			return nil
		}
		if x == nil {
			return nil
		}
		as.SetNative(x)
		if h, ok := x.(heapMover); ok {
			if brk, hintMin, ok := h.Heap(); ok {
				as.SetHeap(brk, hintMin)
			}
		}
		if dynamic {
			return wholePages(exe)
		}
		return nil // one code segment (others are interpreted)
	}
	return nil
}

// wholePages returns the program headers of exe with its writable PT_LOAD
// widened to whole pages, so that the dynamic linker does not give the rest
// of their first and last pages to malloc (musl's reclaim_gaps): memory
// below 4 GB is slow for the shared libraries, which run as they are.
func wholePages(exe io.ReaderAt) []byte {
	var eh [64]byte
	if _, err := exe.ReadAt(eh[:], 0); err != nil {
		return nil
	}
	le := binary.LittleEndian
	off, ent, n := le.Uint64(eh[32:]), int(le.Uint16(eh[54:])), int(le.Uint16(eh[56:]))
	if ent < 56 || n == 0 || n > 256 {
		return nil
	}
	b := make([]byte, ent*n)
	if _, err := exe.ReadAt(b, int64(off)); err != nil {
		return nil
	}
	const page = 4096
	for i := 0; i < n; i++ {
		ph := b[i*ent:]
		if le.Uint32(ph) != uint32(elf.PT_LOAD) || elf.ProgFlag(le.Uint32(ph[4:]))&elf.PF_W == 0 {
			continue
		}
		poff, va, filesz, memsz := le.Uint64(ph[8:]), le.Uint64(ph[16:]), le.Uint64(ph[32:]), le.Uint64(ph[40:])
		d := va % page
		if poff < d {
			continue
		}
		end := (va + memsz + page - 1) &^ (page - 1)
		le.PutUint64(ph[8:], poff-d)
		le.PutUint64(ph[16:], va-d)
		le.PutUint64(ph[24:], va-d)
		le.PutUint64(ph[32:], filesz+d)
		le.PutUint64(ph[40:], end-(va-d))
	}
	return b
}

// codeOf returns the part of the code segment ph that its executable
// sections cover (the whole segment without section headers): a linker may
// put the ELF header, .rodata and more in it too.
func codeOf(f *elf.File, ph *elf.Prog) (va, size uint64) {
	lo, hi := ph.Vaddr+ph.Filesz, ph.Vaddr
	for _, s := range f.Sections {
		if s.Flags&elf.SHF_EXECINSTR != 0 && s.Type == elf.SHT_PROGBITS && s.Addr >= ph.Vaddr && s.Addr+s.Size <= ph.Vaddr+ph.Filesz {
			lo, hi = min(lo, s.Addr), max(hi, s.Addr+s.Size)
		}
	}
	if lo >= hi {
		lo, hi = ph.Vaddr, ph.Vaddr+ph.Filesz
	}
	lo &^= 3
	return lo, (hi - lo) &^ 3
}

// goFuncs returns where a Go program's functions are (from .gopclntab),
// merged into ranges; nil if it cannot tell.
func goFuncs(f *elf.File) [][2]uint64 {
	pcln, text := f.Section(".gopclntab"), f.Section(".text")
	if pcln == nil || text == nil {
		return nil
	}
	b, err := pcln.Data()
	if err != nil {
		return nil
	}
	tab, err := gosym.NewTable(nil, gosym.NewLineTable(b, text.Addr))
	if err != nil {
		return nil
	}
	var r [][2]uint64
	for _, fn := range tab.Funcs {
		if n := len(r); n > 0 && fn.Entry <= r[n-1][1] && fn.Entry >= r[n-1][0] {
			r[n-1][1] = max(r[n-1][1], fn.End)
			continue
		}
		r = append(r, [2]uint64{fn.Entry, fn.End})
	}
	return r
}

// translateAgain translates the code of a restored program again: the code
// that was translated, read back from the address space. Bit 63 of va is
// set for code that may use every register; goRanges are as Translate's.
func (k *Kernel) translateAgain(as *mm.AddressSpace, va, n uint64, goRanges [][2]uint64) {
	tr, ok := any(k.M).(translator)
	if !ok {
		return
	}
	allRegs := va>>63 != 0
	va &^= 1 << 63
	text := make([]byte, n)
	if err := as.CopyIn(va, text); err != nil {
		return // interpreted then
	}
	if x, err := tr.Translate(va, text, allRegs, goRanges); err == nil && x != nil {
		as.SetNative(x)
	}
}
