package kernel

import (
	"debug/elf"
	"fmt"
	"io"
	"os"

	"github.com/shibukawa/bacon/internal/mm"
)

// translator is implemented by machines that cannot run code at low
// addresses as it is (vm's stub backend on a Mac): they translate it.
// allRegs is for code that may use every register, x18 included (any but
// Go's, which leaves x18 to the translation).
type translator interface {
	Translate(textVA uint64, text []byte, allRegs bool) (any, error)
}

// translateLow has the machine translate the code of a program fixed below
// 4 GB (static executables that are not PIE: Go's default for linux/arm64,
// C's at 0x400000), if the machine needs it; other programs run as they
// are, or are interpreted.
func (k *Kernel) translateLow(as *mm.AddressSpace, exe io.ReaderAt) {
	tr, ok := any(k.M).(translator)
	if !ok {
		return
	}
	f, err := elf.NewFile(exe)
	if err != nil || f.Machine != elf.EM_AARCH64 || f.Type != elf.ET_EXEC {
		return
	}
	goProg := f.Section(".go.buildinfo") != nil || f.Section(".note.go.buildid") != nil
	for _, ph := range f.Progs {
		if ph.Type != elf.PT_LOAD || ph.Flags&elf.PF_X == 0 {
			continue
		}
		if ph.Vaddr+ph.Memsz > 1<<32 || ph.Filesz == 0 {
			return
		}
		text := make([]byte, ph.Filesz&^3)
		if _, err := ph.ReadAt(text, 0); err != nil {
			return
		}
		x, err := tr.Translate(ph.Vaddr, text, !goProg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "bacon: translate the code at %#x: %v\n", ph.Vaddr, err)
			return
		}
		if x != nil {
			as.SetNative(x)
		}
		return // one code segment (others are interpreted)
	}
}

// translateAgain translates the code of a restored program again: the code
// that was translated, read back from the address space. Bit 63 of va is
// set for code that may use every register.
func (k *Kernel) translateAgain(as *mm.AddressSpace, va, n uint64) {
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
	if x, err := tr.Translate(va, text, allRegs); err == nil && x != nil {
		as.SetNative(x)
	}
}
