package vm

import (
	"encoding/binary"
	"testing"
	"unsafe"

	"github.com/shibukawa/bacon/internal/a64"
	"github.com/shibukawa/bacon/internal/xlate"
)

type pageBus map[uint64][]byte

func (b pageBus) Walk(va uint64) (unsafe.Pointer, a64.Perm, uint32) {
	p, ok := b[va&^(a64.PageSize-1)]
	if !ok {
		return nil, 0, a64.FSCTranslation
	}
	return unsafe.Pointer(&p[0]), a64.PermRead | a64.PermWrite | a64.PermExec, 0
}

// The thunks branch to code that runs as it is directly, and to the
// translation of the program's code through the table.
func TestThunks(t *testing.T) {
	const (
		win    = 0x7E00_0000_0000
		native = 0x7E00_1000_0000 // NativeBit set
		guest  = 0x40_1000        // the program's
		code   = xlate.CodeVA + 0x40
	)
	w := thunks()
	b := make([]byte, 4*len(w))
	for i, x := range w {
		binary.LittleEndian.PutUint32(b[i*4:], x)
	}
	bus := pageBus{}
	for off := 0; off < len(b); off += a64.PageSize {
		p := make([]byte, a64.PageSize)
		copy(p, b[off:])
		bus[win+winThunks+uint64(off)] = p
	}
	table := make([]byte, a64.PageSize)
	binary.LittleEndian.PutUint64(table[(xlate.TableBase+2*guest)%a64.PageSize:], code)
	bus[(xlate.TableBase+2*guest)&^(a64.PageSize-1)] = table
	for _, c := range []struct {
		insn   uint32
		target uint64
		want   uint64
	}{
		{0xD65F03C0, guest, code},           // ret, to the program
		{0xD65F03C0, native, native},        // ret, to a library
		{0xD61F0000 | 17<<5, guest, code},   // br x17
		{0xD63F0000 | 3<<5, native, native}, // blr x3
		{0xD63F0000 | 16<<5, guest, code},   // blr x16
	} {
		off, call, ok := thunkFor(c.insn)
		if !ok || call != (c.insn>>21&3 == 1) {
			t.Fatalf("%08x: thunk %v, call %v", c.insn, ok, call)
		}
		cpu := &a64.CPU{Bus: bus}
		cpu.X[c.insn>>5&31] = c.target
		cpu.PC = win + uint64(off)
		for n := 0; n < 8 && cpu.PC >= win && cpu.PC < win+winSize; n++ {
			if x := cpu.Step(); x != nil {
				t.Fatalf("%08x: exception %d at %#x", c.insn, x.Kind, cpu.PC)
			}
		}
		if cpu.PC != c.want {
			t.Errorf("%08x to %#x: at %#x, want %#x", c.insn, c.target, cpu.PC, c.want)
		}
		if n := c.insn >> 5 & 31; cpu.X[n] != c.target {
			t.Errorf("%08x: x%d changed", c.insn, n)
		}
	}
}
