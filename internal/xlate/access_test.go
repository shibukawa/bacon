package xlate

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/shibukawa/bacon/internal/a64"
)

// Access makes the access as the instruction does, through the alias for
// memory below 4 GB, and leaves the registers as the instruction does.
func TestAccess(t *testing.T) {
	text := assemble(t, `
	ldr x2, [x0, #8]
	ldr x0, [x0, #16]
	ldr x6, [x1, x6]
	ldr x7, [x8, x9, lsl #3]
	ldr w10, [x0, w11, uxtw #2]
	ldp x2, x3, [x0], #16
	ldr x4, [x0, #8]!
	str x5, [x0, #24]
	str x5, [x0, x11]
	ld1 {v0.16b}, [x0], #16
	ldr q1, [x0, x11]
	ldaxr x12, [x0]
	stlxr w13, x12, [x0]
	ldadd x14, x15, [x0]
	stp x16, x17, [x0, #-16]
`)
	const nat = 0x7200_0000_0000 // where the code runs as it is
	data := make([]byte, 4096)
	for i := range data {
		data[i] = byte(i*7 + 3)
	}
	le := binary.LittleEndian
	for i := 0; i+4 <= len(text); i += 4 {
		w := le.Uint32(text[i:])
		code, spilled, ok := Access(w)
		if !ok {
			t.Errorf("%08x: no access", w)
			continue
		}
		init := func(c *a64.CPU) {
			for r := range 31 {
				c.X[r] = dataVA + 0x400 + uint64(r)*8
			}
			c.X[6], c.X[11] = 0x10, 0x20
			c.X[1] = dataVA + 0x200 // x1 + x6: below 4 GB
			c.X[8] = nat            // x8 + x9*8 too, with x8 above it
			d := int64(dataVA+0x300) - int64(nat)
			c.X[9] = uint64(d / 8)
			c.SP = stackVA + 0x800
		}
		mem := func(alias bool) pages {
			m := pages{}
			m.put(dataVA, data)
			m.put(stackVA, make([]byte, 4096))
			if alias {
				m[dataVA+AliasBase] = m[dataVA]
			}
			return m
		}
		orig := mem(false)
		ins := make([]byte, 8)
		le.PutUint32(ins, w)
		le.PutUint32(ins[4:], 0xD4200000) // brk
		orig.put(nat, ins)
		want, _ := run(t, orig, nat, init)

		tr := mem(true)
		b := make([]byte, 4*len(code)+4)
		for k, x := range code {
			le.PutUint32(b[4*k:], x)
		}
		le.PutUint32(b[4*len(code):], 0xD4200000)
		tr.put(nat, b)
		got, _ := run(t, tr, nat, init)
		if spilled < 0 {
			t.Errorf("%08x: no register kept", w)
		}
		for r := range 31 {
			if got.X[r] != want.X[r] {
				t.Errorf("%08x: x%d = %#x, want %#x", w, r, got.X[r], want.X[r])
			}
		}
		if got.V != want.V {
			t.Errorf("%08x: vector registers differ", w)
		}
		at := uint64(stackVA + 0x800 - -SpillOff - stackVA)
		copy(tr[stackVA][at:at+8], orig[stackVA][at:])
		for _, va := range []uint64{dataVA, stackVA} {
			if !bytes.Equal(tr[va], orig[va]) {
				t.Errorf("%08x: memory at %#x differs", w, va)
			}
		}
	}
}
