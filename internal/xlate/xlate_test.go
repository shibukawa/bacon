package xlate

import (
	"bytes"
	"debug/macho"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"unsafe"

	"github.com/shibukawa/bacon/internal/a64"
)

// pages is guest memory for the interpreter: 4 KB pages by address, some
// shared by two addresses (the aliases).
type pages map[uint64][]byte

func (p pages) Walk(va uint64) (unsafe.Pointer, a64.Perm, uint32) {
	b, ok := p[va&^(a64.PageSize-1)]
	if !ok {
		return nil, 0, a64.FSCTranslation
	}
	return unsafe.Pointer(&b[0]), a64.PermRead | a64.PermWrite | a64.PermExec, 0
}

func (p pages) put(va uint64, b []byte) {
	for off := 0; off < len(b); off += a64.PageSize {
		page := make([]byte, a64.PageSize)
		copy(page, b[off:])
		p[va+uint64(off)] = page
	}
}

// assemble assembles AArch64 code with the system's compiler.
func assemble(t *testing.T, src string) []byte {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("assembles with the Mac's compiler")
	}
	dir := t.TempDir()
	s, o := filepath.Join(dir, "a.s"), filepath.Join(dir, "a.o")
	if err := os.WriteFile(s, []byte(".text\n.p2align 2\n_f:\n"+src), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cc", "-c", "-arch", "arm64", "-o", o, s).CombinedOutput(); err != nil {
		t.Skipf("no assembler: %v: %s", err, out)
	}
	f, err := macho.Open(o)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := f.Section("__text").Data()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const (
	textVA  = 0x40_0000
	dataVA  = 0x41_0000
	stackVA = 0x7000_0000_0000
)

// run runs code from pc until an exception, on mem, from the state init.
func run(t *testing.T, mem pages, pc uint64, init func(*a64.CPU)) (*a64.CPU, *a64.Exception) {
	t.Helper()
	c := &a64.CPU{Bus: mem, Feat: a64.Features{LSE: true, RCPC: true}}
	init(c)
	c.PC = pc
	return c, c.Run()
}

// The translation runs as the program does, on memory below 4 GB through
// the aliases.
func TestTranslateRuns(t *testing.T) {
	testTranslateRuns(t, Options{}, "")
}

// With AllRegs, also for code that uses x18 and the registers borrowed.
func TestTranslateRunsAllRegs(t *testing.T) {
	testTranslateRuns(t, Options{AllRegs: true}, `
	add x18, x0, #8
	ldr x18, [x18]
	str x18, [x0, #24]
	mov x18, #16
	ldr x17, [x0, x18]
	ldr x18, [x0, x18]
	mov x16, x0
	ldp x16, x17, [x16]
	stp x16, x17, [x0, #32]!
	ldr q3, lit
	str q3, [x0, #-16]
	adr x17, sub3
	blr x17
	mov x18, x0
	str x15, [x18, #8]
	adr x18, sub3
	blr x18
	ldaxr x18, [x0]
	stlxr w17, x18, [x0]
	ldr x18, [x0], #-16
	ldr x16, [x0, #16]!
	stp x17, x18, [x0, #-16]
	dc zva, x0
	ldr x15, [x0, #-16]
	b l2
sub3:
	add x18, x30, #4
	mov x15, #77
	ret
l2:
`)
}

func testTranslateRuns(t *testing.T, opts Options, more string) {
	text := assemble(t, more+`
	ldr x2, [x0]
	ldr x3, [x0, #8]!
	ldr x4, [x0], #8
	ldp x5, x6, [x0, #16]
	ldp x7, x8, [x0, #-16]!
	stp x2, x3, [x0], #32
	stur x4, [x0, #-8]
	ldur x9, [x0, #-8]
	mov x10, #3
	ldr x11, [x0, x10, lsl #3]
	str x11, [sp, #-16]!
	ldr x12, [sp], #16
	adr x13, lit
	ldr x14, lit
	ldr w27, lit
	bl sub1
	adr x15, sub2
	blr x15
	mov x17, #0 // x16 and x17 do not live across calls (AAPCS64)
	mov x16, #5
loop:
	subs x16, x16, #1
	add x17, x17, x16
	b.ne loop
	cbz x16, z1
	mov x19, #99
z1:
	tbnz x17, #1, t1
	mov x20, #7
t1:
	cmp x17, #10
	ld1 {v0.16b, v1.16b}, [x0], #32
	st1 {v0.16b}, [x0]
	ld1 {v2.d}[1], [x0], #8
	casal x21, x22, [x0]
	ldaxr x23, [x0]
	stlxr w24, x23, [x0]
	ldadd x25, x26, [x0]
	mov x28, sp
	svc #0
sub1:
	add x25, x25, #1
	ret
sub2:
	add x26, x26, #2
	ret
lit:
	.quad 0x1122334455667788
`)
	data := make([]byte, 4096)
	for i := range data {
		data[i] = byte(i*7 + 3)
	}
	init := func(c *a64.CPU) {
		c.X[0] = dataVA + 0x100
		c.X[22] = 0x5555
		c.SP = stackVA + 0x800
	}

	orig := pages{}
	orig.put(textVA, text)
	orig.put(dataVA, data)
	orig.put(stackVA, make([]byte, 4096))
	want, x := run(t, orig, textVA, init)
	if x.Kind != a64.ExcSVC {
		t.Fatalf("program: exception %d at %#x", x.Kind, want.PC)
	}

	im, err := Translate(text, textVA, opts)
	if err != nil {
		t.Fatal(err)
	}
	tr := pages{}
	tr.put(textVA, text)
	tr.put(dataVA, data)
	for _, va := range []uint64{textVA, dataVA} {
		tr[va+AliasBase] = tr[va] // the same memory
	}
	tr.put(stackVA, make([]byte, 4096))
	code := make([]byte, 4*len(im.Code))
	for i, w := range im.Code {
		binary.LittleEndian.PutUint32(code[4*i:], w)
	}
	tr.put(CodeVA, code)
	tr.put(TableBase+2*textVA, im.Table())
	entry, _ := im.ToNative(textVA)
	got, x := run(t, tr, entry, init)
	if x.Kind != a64.ExcBRK || x.Imm != BrkSVC {
		t.Fatalf("translation: exception %d (%#x) at %#x", x.Kind, x.Imm, got.PC)
	}
	if pc, start, ok := im.ToGuest(got.PC); !ok || !start || pc != want.PC {
		t.Errorf("stopped at %#x (guest %#x, start %v), want %#x", got.PC, pc, start, want.PC)
	}
	for r := range 31 {
		if (r != 18 || opts.AllRegs) && got.X[r] != want.X[r] {
			t.Errorf("x%d = %#x, want %#x", r, got.X[r], want.X[r])
		}
	}
	if got.SP != want.SP || got.NZCV != want.NZCV || got.V != want.V {
		t.Errorf("sp %#x nzcv %#x v %v; want %#x %#x %v", got.SP, got.NZCV, got.V[:3], want.SP, want.NZCV, want.V[:3])
	}
	if opts.AllRegs {
		// Where registers were kept, below SP.
		at := want.SP - stackVA - -SpillOff
		copy(tr[stackVA][at:at+8], orig[stackVA][at:])
	}
	for _, va := range []uint64{dataVA, stackVA} {
		if !bytes.Equal(tr[va], orig[va]) {
			t.Errorf("memory at %#x differs", va)
		}
	}
}

// ADRP and literal loads give the program's addresses.
func TestTranslateADRP(t *testing.T) {
	const pc = textVA + 0x1234
	// adrp x3, #+2 pages
	w := uint32(0x90000000 | 2<<29&0x60000000 | 3)
	text := make([]byte, 0x1238)
	binary.LittleEndian.PutUint32(text[0x1234:], w)
	im, err := Translate(text, textVA, Options{})
	if err != nil {
		t.Fatal(err)
	}
	mem := pages{}
	code := make([]byte, 4*len(im.Code))
	for i, w := range im.Code {
		binary.LittleEndian.PutUint32(code[4*i:], w)
	}
	mem.put(CodeVA, code)
	entry, _ := im.ToNative(pc)
	c := &a64.CPU{Bus: mem}
	c.PC = entry
	c.Step()
	c.Step()
	if want := uint64(pc&^0xFFF + 2<<12); c.X[3] != want {
		t.Errorf("x3 = %#x, want %#x", c.X[3], want)
	}
}

// With FastSVC, svc #0 calls the stub's code with x16 and x30 saved, and
// the program goes on past it with them as they were.
func TestTranslateFastSVC(t *testing.T) {
	text := make([]byte, 8)
	binary.LittleEndian.PutUint32(text[0:], 0xD4000001) // svc #0
	binary.LittleEndian.PutUint32(text[4:], 0xD4200020) // brk #1
	im, err := Translate(text, textVA, Options{FastSVC: true})
	if err != nil {
		t.Fatal(err)
	}
	mem := pages{}
	code := make([]byte, 4*len(im.Code))
	for i, w := range im.Code {
		binary.LittleEndian.PutUint32(code[4*i:], w)
	}
	mem.put(CodeVA, code)
	stub := make([]byte, 8)
	binary.LittleEndian.PutUint32(stub, 0xD65F03C0) // the stub's code: ret
	mem.put(SyscallVA, stub)
	mem.put(stackVA, make([]byte, 4096))
	c := &a64.CPU{Bus: mem}
	c.X[16], c.X[30], c.SP = 0x1616, 0x3030, stackVA+0x800
	c.PC, _ = im.ToNative(textVA)
	var ret uint64
	for range 10 {
		if c.PC == SyscallVA {
			ret = c.X[30]
		}
		if x := c.Step(); x != nil {
			if x.Kind != a64.ExcBRK || x.Imm != 1 {
				t.Fatalf("exception %d at %#x", x.Kind, c.PC)
			}
			break
		}
	}
	if c.X[16] != 0x1616 || c.X[30] != 0x3030 || c.SP != stackVA+0x800 {
		t.Errorf("x16 %#x x30 %#x sp %#x after the call", c.X[16], c.X[30], c.SP)
	}
	if svc, ok := im.SyscallReturn(ret); !ok || svc != textVA {
		t.Errorf("return %#x: svc %#x %v", ret, svc, ok)
	}
}

// BC.cond (a B.cond with a hint, bit 4) branches to the translation too.
func TestTranslateBCCond(t *testing.T) {
	text := make([]byte, 12)
	binary.LittleEndian.PutUint32(text[0:], 0x54000040|1<<4|0) // bc.eq +8
	binary.LittleEndian.PutUint32(text[4:], 0xF9400020)        // ldr x0, [x1]: longer translated
	binary.LittleEndian.PutUint32(text[8:], 0xD4200040)        // brk #2
	im, err := Translate(text, textVA, Options{})
	if err != nil {
		t.Fatal(err)
	}
	mem := pages{}
	code := make([]byte, 4*len(im.Code))
	for i, w := range im.Code {
		binary.LittleEndian.PutUint32(code[4*i:], w)
	}
	mem.put(CodeVA, code)
	c := &a64.CPU{Bus: mem}
	c.NZCV = 0x4000_0000 // Z: taken
	c.PC, _ = im.ToNative(textVA)
	x := c.Run()
	if x.Kind != a64.ExcBRK || x.Imm != 2 {
		t.Errorf("exception %d (#%d) at %#x, want brk #2", x.Kind, x.Imm, c.PC)
	}
}

// What Load makes of a translation's Code, Starts and Direct (as cached) has
// the same table.
func TestLoad(t *testing.T) {
	text, va, _ := goProgram(t)
	for _, opts := range []Options{{}, {AllRegs: true}} {
		im, err := Translate(text, va, opts)
		if err != nil {
			t.Fatal(err)
		}
		lo, err := Load(text, va, opts, im.Code, im.Starts, im.Direct)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(lo.Table(), im.Table()) {
			t.Errorf("%+v: the tables differ", opts)
		}
		if _, err := Load(text, va, opts, im.Code[:len(im.Code)-1], im.Starts, im.Direct); err == nil {
			t.Errorf("%+v: loaded a translation that does not fit", opts)
		}
	}
}

// Indirect branches to code that runs as it is (NativeBit set) go there
// themselves, with the program's return address; that code returns, and
// calls back, through the table (as the stub's thunks do).
func TestTranslateNative(t *testing.T) {
	const natVA = 0x7200_0000_0000
	text := assemble(t, `
	ldr x15, nat
	blr x15
	bl tail
	ldr x15, nat3
	adr x14, cb
	blr x15
	mov x13, x30
	svc #0
tail:
	ldr x16, nat
	br x16
cb:
	add x2, x2, #3
	ret
nat:
	.quad 0x720000000000
nat3:
	.quad 0x720000000100
`)
	le := binary.LittleEndian
	// toTable branches to the translation of the guest address in xr.
	toTable := func(r uint32) []uint32 {
		return []uint32{
			0x8B000000 | r<<16 | r<<5 | 17,           // add x17, xr, xr
			0xB2400000 | 20<<16 | 1<<10 | 17<<5 | 17, // orr x17, x17, #TableBase
			0xF9400000 | 17<<5 | 17,                  // ldr x17, [x17]
			0xD61F0000 | 17<<5,                       // br x17
		}
	}
	tbz46 := func(r uint32, words int) uint32 { return 0xB6000000 | 14<<19 | uint32(words)<<5 | r }
	ret := func(thunk bool) []uint32 { // ret, or the stub's thunk for it
		if !thunk {
			return []uint32{0xD65F03C0}
		}
		return append([]uint32{tbz46(30, 2), 0xD65F03C0}, toTable(30)...)
	}
	native := func(thunk bool) []byte {
		w := make([]uint32, 0x100/4)
		copy(w, append([]uint32{0x91000400}, ret(thunk)...)) // add x0, x0, #1
		f := []uint32{0xA9BF7BFD}                            // stp x29, x30, [sp, #-16]!
		if thunk {
			f = append(f, 0x94000000|9) // bl the thunk for x14, 9 words on
		} else {
			f = append(f, 0xD63F0000|14<<5) // blr x14
		}
		f = append(f, 0xA8C17BFD, 0x91000821) // ldp x29, x30, [sp], #16; add x1, x1, #2
		f = append(f, ret(thunk)...)
		for len(f) < 10 {
			f = append(f, 0xD4200000)
		}
		f = append(f, tbz46(14, 2), 0xD61F0000|14<<5) // the thunk: br x14 ...
		f = append(f, toTable(14)...)                 // ... or its translation
		w = append(w, f...)
		b := make([]byte, 4*len(w))
		for i, x := range w {
			le.PutUint32(b[4*i:], x)
		}
		return b
	}
	init := func(c *a64.CPU) { c.SP = stackVA + 0x800 }
	orig := pages{}
	orig.put(textVA, text)
	orig.put(natVA, native(false))
	orig.put(stackVA, make([]byte, 4096))
	want, x := run(t, orig, textVA, init)
	if x.Kind != a64.ExcSVC || want.X[0] != 2 || want.X[1] != 2 || want.X[2] != 3 {
		t.Fatalf("program: exception %d at %#x, x0..x2 %d %d %d", x.Kind, want.PC, want.X[0], want.X[1], want.X[2])
	}
	for _, opts := range []Options{{}, {AllRegs: true}, {AllRegs: true, Go: [][2]uint64{{textVA, textVA + 0x1000}}}} {
		im, err := Translate(text, textVA, opts)
		if err != nil {
			t.Fatal(err)
		}
		tr := pages{}
		tr.put(textVA, text)
		tr[textVA+AliasBase] = tr[textVA]
		tr.put(natVA, native(true))
		tr.put(stackVA, make([]byte, 4096))
		code := make([]byte, 4*len(im.Code))
		for i, w := range im.Code {
			le.PutUint32(code[4*i:], w)
		}
		tr.put(CodeVA, code)
		tr.put(TableBase+2*textVA, im.Table())
		entry, _ := im.ToNative(textVA)
		got, x := run(t, tr, entry, init)
		if x.Kind != a64.ExcBRK || x.Imm != BrkSVC {
			t.Fatalf("%+v: exception %d (%#x) at %#x", opts, x.Kind, x.Imm, got.PC)
		}
		for _, r := range []int{0, 1, 2, 13, 14, 15, 29, 30} {
			if got.X[r] != want.X[r] {
				t.Errorf("%+v: x%d = %#x, want %#x", opts, r, got.X[r], want.X[r])
			}
		}
		if got.SP != want.SP {
			t.Errorf("%+v: sp %#x, want %#x", opts, got.SP, want.SP)
		}
	}
}
