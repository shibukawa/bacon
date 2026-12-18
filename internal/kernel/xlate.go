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
type translator interface {
	Translate(textVA uint64, text []byte) (any, error)
}

// translateLow has the machine translate the code of a static Go program
// fixed below 4 GB (Go's default for linux/arm64), if the machine needs
// it; other programs run as they are, or are interpreted.
func (k *Kernel) translateLow(as *mm.AddressSpace, exe io.ReaderAt) {
	tr, ok := any(k.M).(translator)
	if !ok {
		return
	}
	f, err := elf.NewFile(exe)
	if err != nil || f.Machine != elf.EM_AARCH64 || f.Type != elf.ET_EXEC {
		return
	}
	if f.Section(".go.buildinfo") == nil && f.Section(".note.go.buildid") == nil {
		return // Go leaves x18 alone, which the translation needs
	}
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
		x, err := tr.Translate(ph.Vaddr, text)
		if err != nil {
			fmt.Fprintf(os.Stderr, "bacon: translate the code at %#x: %v\n", ph.Vaddr, err)
			return
		}
		if x != nil {
			as.SetNative(x)
		}
		return // one code segment: Go's
	}
}

// translateAgain translates the code of a restored program again: the code
// that was translated, read back from the address space.
func (k *Kernel) translateAgain(as *mm.AddressSpace, va, n uint64) {
	tr, ok := any(k.M).(translator)
	if !ok {
		return
	}
	text := make([]byte, n)
	if err := as.CopyIn(va, text); err != nil {
		return // interpreted then
	}
	if x, err := tr.Translate(va, text); err == nil && x != nil {
		as.SetNative(x)
	}
}
