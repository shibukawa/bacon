//go:build arm64 && (darwin || linux)

package a64

import (
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"
	"unsafe"

	"github.com/shibukawa/bacon/internal/a64/native"
)

// The interpreter is checked against the host CPU: the same instructions
// run natively and interpreted, from the same registers and memory.

// testRegs are the registers instructions under test may use.
var testRegs = func() []uint32 {
	var r []uint32
	for i := uint32(0); i <= 26; i++ {
		if i != 18 {
			r = append(r, i)
		}
	}
	return r
}()

type differ struct {
	t   *testing.T
	nat *native.Runner
	buf []byte // page aligned, memory operands point into it
	rnd *rand.Rand
}

func newDiffer(t *testing.T) *differ {
	n, err := native.NewRunner()
	if err != nil {
		t.Fatal(err)
	}
	raw := make([]byte, 3*PageSize)
	off := (PageSize - int(uintptr(unsafe.Pointer(&raw[0])))%PageSize) % PageSize
	// A64_SEED picks other random instances.
	seed, _ := strconv.ParseUint(os.Getenv("A64_SEED"), 10, 64)
	return &differ{t: t, nat: n, buf: raw[off : off+2*PageSize], rnd: rand.New(rand.NewPCG(1, 2+seed))}
}

// mid is an address in the middle of the buffer, for memory operands.
func (d *differ) mid() uint64 { return uint64(uintptr(unsafe.Pointer(&d.buf[PageSize]))) }

func (d *differ) randomState() native.State {
	var st native.State
	for i := range st.X {
		switch d.rnd.IntN(4) {
		case 0:
			st.X[i] = uint64(d.rnd.IntN(64))
		case 1:
			st.X[i] = d.rnd.Uint64()
		case 2:
			st.X[i] = uint64(int64(-d.rnd.IntN(64)))
		default:
			st.X[i] = uint64(d.rnd.Uint32())
		}
	}
	st.NZCV = uint64(d.rnd.IntN(16)) << 28
	for i := range st.V {
		st.V[i] = [2]uint64{d.rnd.Uint64(), d.rnd.Uint64()}
	}
	return st
}

// check runs insns both ways from st and compares the results.
func (d *differ) check(insns []uint32, st native.State) bool {
	d.t.Helper()
	for i := range d.buf {
		d.buf[i] = byte(d.rnd.Uint32())
	}
	before := append([]byte(nil), d.buf...)

	c := &CPU{Bus: bufBus{unsafe.Pointer(&d.buf[0]), uintptr(len(d.buf))},
		Feat: allFeatures}
	copy(c.X[:27], st.X[:])
	c.NZCV, c.FPCR, c.FPSR, c.V = st.NZCV, st.FPCR, st.FPSR, st.V
	// Interpret the instructions one by one, at the addresses the host
	// runs them at (for ADR and the like).
	for i, w := range insns {
		c.PC = d.nat.Addr() + uint64(4*i)
		if !c.step(w) {
			d.t.Errorf("%s: interpreter: exception %+v", disasm(insns), c.exc)
			return false
		}
	}
	got := append([]byte(nil), d.buf...)
	copy(d.buf, before)

	nst := st
	if err := d.nat.Run(insns, &nst); err != nil {
		d.t.Fatal(err)
	}
	ok := true
	for _, r := range testRegs {
		if c.X[r] != nst.X[r] {
			d.t.Errorf("%s: X%d = %#x, want %#x (in %#x)", disasm(insns), r, c.X[r], nst.X[r], st.X[r])
			ok = false
		}
	}
	if c.NZCV != nst.NZCV {
		d.t.Errorf("%s: NZCV = %#x, want %#x", disasm(insns), c.NZCV, nst.NZCV)
		ok = false
	}
	for i := range c.V {
		if c.V[i] != nst.V[i] {
			d.t.Errorf("%s: V%d = %#x, want %#x (in %#x)", disasm(insns), i, c.V[i], nst.V[i], st.V[i])
			ok = false
		}
	}
	if c.FPSR != nst.FPSR&0xF800009F && checkFPSR {
		d.t.Errorf("%s: FPSR = %#x, want %#x (FPCR %#x)", disasm(insns), c.FPSR, nst.FPSR, st.FPCR)
		ok = false
	}
	for i := range got {
		if got[i] != d.buf[i] {
			d.t.Errorf("%s: memory at +%#x = %#x, want %#x", disasm(insns), i, got[i], d.buf[i])
			ok = false
			break
		}
	}
	return ok
}

// allFeatures are the optional features the host is expected to have
// (all Apple M1 has).
var allFeatures = Features{LSE: true, CRC32: true, RCPC: true, AES: true, SHA1: true, SHA2: true,
	SHA512: true, SHA3: true, FP16: true, FHM: true, RDM: true, DotProd: true}

// checkFPSR compares the cumulative floating-point exception flags too.
var checkFPSR = false

func disasm(insns []uint32) string {
	s := ""
	for _, w := range insns {
		s += fmt.Sprintf("%08x ", w)
	}
	return s
}

// field describes where a random operand goes in an encoding.
type field struct {
	shift, width uint32
	reg          bool // a register from testRegs
}

// template is an instruction family: fixed bits, and fields to fill.
type template struct {
	name   string
	fixed  uint32
	fields []field
}

func (d *differ) fill(tp template) uint32 {
	w := tp.fixed
	for _, f := range tp.fields {
		var v uint32
		if f.reg {
			v = testRegs[d.rnd.IntN(len(testRegs))]
		} else {
			v = d.rnd.Uint32() & (1<<f.width - 1)
		}
		w |= v << f.shift
	}
	return w
}

var (
	rd = field{0, 5, true}
	rn = field{5, 5, true}
	rm = field{16, 5, true}
	ra = field{10, 5, true}
)

func f(shift, width uint32) field { return field{shift, width, false} }

// runFamilies checks n random instances of each family; encodings the
// interpreter calls undefined are skipped (the host might trap on them).
func (d *differ) runFamilies(families []template, n int) {
	for _, tp := range families {
		fails, checked := 0, 0
		defer func() { d.t.Logf("%-20s %d checked", tp.name, checked) }()
		for i := 0; i < n && fails < 3; i++ {
			w := d.fill(tp)
			probe := &CPU{Bus: bufBus{}, Feat: allFeatures}
			probe.X[31] = 0
			if !probe.decodes(w) {
				continue
			}
			st := d.randomState()
			checked++
			if !d.check([]uint32{w}, st) {
				d.t.Logf("family %s", tp.name)
				fails++
			}
		}
	}
}

// decodes reports whether the interpreter accepts w (by executing it on a
// scratch CPU with no memory: only an undefined instruction counts).
func (c *CPU) decodes(w uint32) bool {
	c.PC = 0x1000
	if c.step(w) {
		return true
	}
	return c.exc.Kind != ExcUndefined && c.exc.Kind != ExcSysReg
}

func TestDiffInteger(t *testing.T) {
	d := newDiffer(t)
	families := []template{
		{"add/sub imm", 0x11000000, []field{f(31, 1), f(29, 2), f(22, 1), f(10, 12), rn, rd}},
		{"logical imm", 0x12000000, []field{f(31, 1), f(29, 2), f(22, 1), f(16, 6), f(10, 6), rn, rd}},
		{"move wide", 0x12800000, []field{f(31, 1), f(29, 2), f(21, 2), f(5, 16), rd}},
		{"bitfield", 0x13000000, []field{f(31, 1), f(29, 2), f(22, 1), f(16, 6), f(10, 6), rn, rd}},
		{"extr", 0x13800000, []field{f(31, 1), f(22, 1), rm, f(10, 6), rn, rd}},
		{"logical reg", 0x0A000000, []field{f(31, 1), f(29, 2), f(22, 2), f(21, 1), rm, f(10, 6), rn, rd}},
		{"add/sub shifted", 0x0B000000, []field{f(31, 1), f(29, 2), f(22, 2), rm, f(10, 6), rn, rd}},
		{"add/sub extended", 0x0B200000, []field{f(31, 1), f(29, 2), rm, f(13, 3), f(10, 3), rn, rd}},
		{"adc/sbc", 0x1A000000, []field{f(31, 1), f(29, 2), rm, rn, rd}},
		{"ccmp reg", 0x3A400000, []field{f(31, 1), f(30, 1), rm, f(12, 4), rn, f(0, 4)}},
		{"ccmp imm", 0x3A400800, []field{f(31, 1), f(30, 1), f(16, 5), f(12, 4), rn, f(0, 4)}},
		{"csel", 0x1A800000, []field{f(31, 1), f(30, 1), rm, f(12, 4), f(10, 1), rn, rd}},
		{"dp1", 0x5AC00000, []field{f(31, 1), f(10, 3), rn, rd}},
		{"dp2", 0x1AC00000, []field{f(31, 1), rm, f(10, 6), rn, rd}},
		{"dp3", 0x1B000000, []field{f(31, 1), f(21, 3), rm, f(15, 1), ra, rn, rd}},
		{"adr", 0x10000000, []field{f(31, 1), f(29, 2), f(5, 19), rd}},
	}
	d.runFamilies(families, 3000)
}

// memFamily is a template whose instructions access memory through Rn (and
// maybe an index in Rm): the state is prepared so that they hit the buffer.
type memFamily struct {
	template
	align   uint64 // base alignment
	index   bool   // Rm is an index register: keep it small
	wback   bool   // writes back the base: Rt (and Rt2) must differ from Rn
	rt2     bool   // bits 14:10 are a second transfer register
	singleR bool   // only one register in the base field matters
}

func (d *differ) runMem(families []memFamily, n int) {
	for _, mf := range families {
		fails, checked := 0, 0
		for i := 0; i < n && fails < 3; i++ {
			w := d.fill(mf.template)
			probe := &CPU{Bus: bufBus{}, Feat: allFeatures}
			if !probe.decodes(w) && probe.exc.Kind == ExcUndefined {
				continue
			}
			rnr, rtr, rmr, rt2r := w>>5&31, w&31, w>>16&31, w>>10&31
			if mf.wback && (rtr == rnr || mf.rt2 && rt2r == rnr) {
				continue
			}
			if mf.index && rmr == rnr {
				continue
			}
			if mf.rt2 && rtr == rt2r { // LDP to one register: unpredictable
				continue
			}
			st := d.randomState()
			delta := (d.rnd.Int64N(512) - 256) &^ int64(mf.align-1)
			st.X[rnr] = uint64(int64(d.mid()) + delta)
			if mf.index {
				st.X[rmr] = uint64(d.rnd.Int64N(64))
			}
			checked++
			if !d.check([]uint32{w}, st) {
				d.t.Logf("family %s", mf.name)
				fails++
			}
		}
		d.t.Logf("%-20s %d checked", mf.name, checked)
	}
}

func TestDiffLoadStore(t *testing.T) {
	d := newDiffer(t)
	rt := field{0, 5, true}
	rt2 := field{10, 5, true}
	families := []memFamily{
		{template: template{"ldr/str uimm", 0x39000000, []field{f(30, 2), f(22, 2), f(10, 6), rn, rt}}, align: 16},
		{template: template{"ldur/stur", 0x38000000, []field{f(30, 2), f(22, 2), f(12, 9), rn, rt}}, align: 16},
		{template: template{"ldr/str pre/post", 0x38000400, []field{f(30, 2), f(22, 2), f(12, 9), f(11, 1), rn, rt}}, align: 16, wback: true},
		{template: template{"ldr/str reg", 0x38200800, []field{f(30, 2), f(22, 2), rm, f(13, 3), f(12, 1), rn, rt}}, align: 16, index: true},
		{template: template{"ldp/stp", 0x28000000, []field{f(30, 2), f(22, 1), f(15, 7), rt2, rn, rt}}, align: 16, rt2: true},
		{template: template{"ldp/stp offset", 0x29000000, []field{f(30, 2), f(22, 1), f(15, 7), rt2, rn, rt}}, align: 16, rt2: true},
		{template: template{"ldp/stp wback", 0x28800000, []field{f(30, 2), f(24, 1), f(22, 1), f(15, 7), rt2, rn, rt}}, align: 16, rt2: true, wback: true},
		{template: template{"simd ldr/str uimm", 0x3D000000, []field{f(30, 2), f(22, 2), f(10, 5), rn, f(0, 5)}}, align: 16},
		{template: template{"simd ldur/stur", 0x3C000000, []field{f(30, 2), f(22, 2), f(12, 9), rn, f(0, 5)}}, align: 16},
		{template: template{"simd ldr/str wback", 0x3C000400, []field{f(30, 2), f(22, 2), f(12, 9), f(11, 1), rn, f(0, 5)}}, align: 16, singleR: true},
		{template: template{"simd ldr/str reg", 0x3C200800, []field{f(30, 2), f(22, 2), rm, f(13, 3), f(12, 1), rn, f(0, 5)}}, align: 16, index: true},
		{template: template{"simd ldp/stp", 0x2C000000, []field{f(30, 2), f(23, 2), f(22, 1), f(15, 7), f(10, 5), rn, f(0, 5)}}, align: 16, rt2: true},
		{template: template{"ld/st multiple", 0x0C000000, []field{f(30, 1), f(22, 1), f(12, 4), f(10, 2), rn, f(0, 5)}}, align: 16},
		{template: template{"ld/st multiple post", 0x0C800000, []field{f(30, 1), f(22, 1), rm, f(12, 4), f(10, 2), rn, f(0, 5)}}, align: 16, index: true},
		{template: template{"ld/st single", 0x0D000000, []field{f(30, 1), f(22, 1), f(21, 1), f(13, 3), f(12, 1), f(10, 2), rn, f(0, 5)}}, align: 16},
		{template: template{"ld/st single post", 0x0D800000, []field{f(30, 1), f(22, 1), f(21, 1), rm, f(13, 3), f(12, 1), f(10, 2), rn, f(0, 5)}}, align: 16, index: true},
		{template: template{"ldar/stlr", 0x08808000, []field{f(30, 2), f(22, 1), f(16, 5), f(10, 5), rn, rt}}, align: 16},
		{template: template{"cas", 0x08A07C00, []field{f(30, 2), f(22, 1), rm, f(15, 1), rn, rt}}, align: 16},
		{template: template{"lse atomics", 0x38200000, []field{f(30, 2), f(22, 2), rm, f(12, 3), rn, rt}}, align: 16},
		{template: template{"swp", 0x38208000, []field{f(30, 2), f(22, 2), rm, rn, rt}}, align: 16},
		{template: template{"ldapr", 0x38BFC000, []field{f(30, 2), rn, rt}}, align: 16},
	}
	d.runMem(families, 2000)
}

// TestDiffExclusive runs load/store exclusive pairs.
func TestDiffExclusive(t *testing.T) {
	d := newDiffer(t)
	for size := uint32(0); size < 4; size++ {
		for _, acq := range []uint32{0, 1} {
			ld := 0x085F7C00 | size<<30 | acq<<15 | 1<<5 | 2         // ldxr w2/x2, [x1]
			st := 0x08007C00 | size<<30 | acq<<15 | 3<<16 | 1<<5 | 4 // stxr w3, w4, [x1]
			s := d.randomState()
			s.X[1] = d.mid()
			d.check([]uint32{ld, st}, s)
		}
	}
	// Pairs.
	for _, sz := range []uint32{0, 1} {
		ld := 0x887F0000 | sz<<30 | 5<<10 | 1<<5 | 2 // ldxp w2, w5, [x1]
		st := 0x88200000 | sz<<30 | 3<<16 | 6<<10 | 1<<5 | 4
		s := d.randomState()
		s.X[1] = d.mid()
		d.check([]uint32{ld, st}, s)
	}
}

// fpValue returns an interesting 64-bit pattern for floating-point tests:
// both its halves are single-precision values, the whole a double.
func (d *differ) fpValue() uint64 {
	s := func() uint64 {
		switch d.rnd.IntN(10) {
		case 0:
			return 0
		case 1:
			return 0x80000000
		case 2:
			return 0x7F800000 | uint64(d.rnd.IntN(2))<<31 // inf
		case 3:
			return 0x7FC00000 | uint64(d.rnd.Uint32()&0x3FFFFF) // qNaN
		case 4:
			return 0x7F800001 | uint64(d.rnd.Uint32()&0x1FFFFF) // sNaN
		case 5:
			return uint64(d.rnd.Uint32() & 0x807FFFFF) // subnormal
		case 6:
			return b32(float32(d.rnd.IntN(2000) - 1000))
		case 7:
			return b32(float32(d.rnd.NormFloat64() * 1e6))
		default:
			return uint64(d.rnd.Uint32())
		}
	}
	switch d.rnd.IntN(10) {
	case 0:
		return 0x8000000000000000
	case 1:
		return 0x7FF0000000000000 | uint64(d.rnd.IntN(2))<<63
	case 2:
		return 0x7FF8000000000000 | d.rnd.Uint64()&0x7FFFFFFFFFFFF
	case 3:
		return 0x7FF0000000000001 | d.rnd.Uint64()&0x3FFFFFFFFFFFF
	case 4:
		return b64(float64(d.rnd.IntN(2000) - 1000))
	case 5:
		return b64(d.rnd.NormFloat64() * 1e12)
	case 6:
		return b64(d.rnd.Float64() * 4)
	case 7:
		return d.rnd.Uint64() & 0x800FFFFFFFFFFFFF // subnormal
	default:
		return s() | s()<<32
	}
}

func (d *differ) fpState() native.State {
	st := d.randomState()
	for i := range st.V {
		st.V[i] = [2]uint64{d.fpValue(), d.fpValue()}
	}
	for _, r := range []int{3, 4, 5} { // some integers to convert
		st.X[r] = uint64(int64(d.rnd.NormFloat64() * 1e9))
	}
	return st
}

func (d *differ) runFP(families []template, n int) {
	for _, tp := range families {
		fails, checked := 0, 0
		for i := 0; i < n && fails < 3; i++ {
			w := d.fill(tp)
			probe := &CPU{Bus: bufBus{}, Feat: allFeatures}
			if !probe.decodes(w) {
				continue
			}
			checked++
			if !d.check([]uint32{w}, d.fpState()) {
				d.t.Logf("family %s", tp.name)
				fails++
			}
		}
		d.t.Logf("%-20s %d checked", tp.name, checked)
	}
}

var (
	vd = f(0, 5)
	vn = f(5, 5)
	vm = f(16, 5)
	va = f(10, 5)
)

func TestDiffFPScalar(t *testing.T) {
	d := newDiffer(t)
	families := []template{
		{"fp 2 source", 0x1E200800, []field{f(22, 2), vm, f(12, 4), vn, vd}},
		{"fp 3 source", 0x1F000000, []field{f(22, 2), f(21, 1), vm, f(15, 1), va, vn, vd}},
		{"fp 1 source", 0x1E204000, []field{f(22, 2), f(15, 6), vn, vd}},
		{"fcmp", 0x1E202000, []field{f(22, 2), vm, vn, f(3, 2)}},
		{"fccmp", 0x1E200400, []field{f(22, 2), vm, f(12, 4), vn, f(4, 1), f(0, 4)}},
		{"fcsel", 0x1E200C00, []field{f(22, 2), vm, f(12, 4), vn, vd}},
		{"fmov imm", 0x1E201000, []field{f(22, 2), f(13, 8), vd}},
		{"fp<->int", 0x1E200000, []field{f(31, 1), f(22, 2), f(19, 2), f(16, 3), rn, rd}},
		{"fp<->fixed", 0x1E000000, []field{f(31, 1), f(22, 2), f(19, 2), f(16, 3), f(10, 6), rn, rd}},
	}
	d.runFP(families, 4000)
}

func (d *differ) runSIMD(families []template, n int) {
	for _, tp := range families {
		fails, checked := 0, 0
		for i := 0; i < n && fails < 3; i++ {
			w := d.fill(tp)
			probe := &CPU{Bus: bufBus{}, Feat: allFeatures}
			if !probe.decodes(w) {
				continue
			}
			st := d.randomState()
			if i%2 == 0 {
				st = d.fpState()
			}
			checked++
			if !d.check([]uint32{w}, st) {
				d.t.Logf("family %s", tp.name)
				fails++
			}
		}
		d.t.Logf("%-22s %d checked", tp.name, checked)
	}
}

func TestDiffSIMD(t *testing.T) {
	d := newDiffer(t)
	q, u := f(30, 1), f(29, 1)
	size := f(22, 2)
	families := []template{
		{"copy", 0x0E000400, []field{q, u, f(16, 5), f(11, 4), rn, rd}},
		{"scalar dup", 0x5E000400, []field{f(16, 5), vn, vd}},
		{"three same", 0x0E200400, []field{q, u, size, vm, f(11, 5), vn, vd}},
		{"scalar three same", 0x5E200400, []field{u, size, vm, f(11, 5), vn, vd}},
		{"two misc", 0x0E200800, []field{q, u, size, f(12, 5), vn, vd}},
		{"scalar two misc", 0x5E200800, []field{u, size, f(12, 5), vn, vd}},
		{"across lanes", 0x0E300800, []field{q, u, size, f(12, 5), vn, vd}},
		{"scalar pairwise", 0x5E300800, []field{u, size, f(12, 5), vn, vd}},
		{"three different", 0x0E200000, []field{q, u, size, vm, f(12, 4), vn, vd}},
		{"scalar three diff", 0x5E200000, []field{u, size, vm, f(12, 4), vn, vd}},
		{"permute", 0x0E000800, []field{q, size, vm, f(12, 3), vn, vd}},
		{"tbl/tbx", 0x0E000000, []field{q, vm, f(13, 2), f(12, 1), vn, vd}},
		{"ext", 0x2E000000, []field{q, vm, f(11, 4), vn, vd}},
		{"modified imm", 0x0F000400, []field{q, u, f(16, 3), f(12, 4), f(11, 1), f(5, 5), vd}},
		{"shift imm", 0x0F000400, []field{q, u, f(19, 4), f(16, 3), f(11, 5), vn, vd}},
		{"scalar shift imm", 0x5F000400, []field{u, f(19, 4), f(16, 3), f(11, 5), vn, vd}},
		{"by element", 0x0F000000, []field{q, u, size, f(21, 1), f(20, 1), f(16, 4), f(12, 4), f(11, 1), vn, vd}},
		{"scalar by element", 0x5F000000, []field{u, size, f(21, 1), f(20, 1), f(16, 4), f(12, 4), f(11, 1), vn, vd}},
	}
	d.runSIMD(families, 6000)
}

// edgeState is randomState with vector lanes often at the extremes of
// 16- and 32-bit integers (to saturate).
func (d *differ) edgeState() native.State {
	st := d.randomState()
	for i := range st.V {
		for h := 0; h < 2; h++ {
			var v uint64
			for k := 0; k < 4; k++ {
				var x uint64
				switch d.rnd.IntN(6) {
				case 0:
					x = 0x8000
				case 1:
					x = 0x7FFF
				case 2:
					x = 0xFFFF
				case 3:
					x = 0
				default:
					x = uint64(d.rnd.Uint32() & 0xFFFF)
				}
				v |= x << (16 * k)
			}
			st.V[i][h] = v
		}
	}
	return st
}

// runState is runSIMD with states from gen, comparing FPSR too.
func (d *differ) runState(families []template, n int, gen func() native.State) {
	checkFPSR = true
	defer func() { checkFPSR = false }()
	for _, tp := range families {
		fails, checked := 0, 0
		for i := 0; i < n && fails < 3; i++ {
			w := d.fill(tp)
			probe := &CPU{Bus: bufBus{}, Feat: allFeatures}
			if !probe.decodes(w) {
				continue
			}
			checked++
			if !d.check([]uint32{w}, gen()) {
				d.t.Logf("family %s", tp.name)
				fails++
			}
		}
		if checked == 0 {
			d.t.Errorf("%s: nothing decodes", tp.name)
		}
		d.t.Logf("%-22s %d checked", tp.name, checked)
	}
}

func TestDiffCrypto(t *testing.T) {
	d := newDiffer(t)
	families := []template{
		{"aes", 0x4E284800, []field{f(12, 2), vn, vd}},
		{"sha 3 reg", 0x5E000000, []field{vm, f(12, 3), vn, vd}},
		{"sha 2 reg", 0x5E280800, []field{f(12, 2), vn, vd}},
		{"sha512 3 reg, rax1", 0xCE608000, []field{vm, f(10, 2), vn, vd}},
		{"sha512su0", 0xCEC08000, []field{vn, vd}},
		{"eor3, bcax", 0xCE000000, []field{f(21, 1), vm, va, vn, vd}},
		{"xar", 0xCE800000, []field{vm, f(10, 6), vn, vd}},
		{"pmull", 0x0E20E000, []field{f(30, 1), f(22, 2), vm, vn, vd}},
	}
	d.runState(families, 3000, d.randomState)
}

// TestFeaturesOff checks that the decoder rejects the optional
// instructions without their features.
func TestFeaturesOff(t *testing.T) {
	for _, w := range []uint32{0x4E284800, 0x5E000000, 0x5E280800, 0xCE608000, 0xCEC08000, 0xCE000000,
		0xCE800000, 0x0EE0E000, 0x6E808400, 0x2E809400, 0x6F40D000, 0x0E401400, 0x0EF8F800, 0x1EE02800,
		0x0E20EC00, 0x0F800000, 0x0F00FC00} {
		c := &CPU{Bus: bufBus{}, Feat: Features{LSE: true, CRC32: true, RCPC: true}}
		if c.decodes(w) {
			t.Errorf("%08x decodes without the features", w)
		}
	}
}

func TestDiffRDMDot(t *testing.T) {
	d := newDiffer(t)
	q, u := f(30, 1), f(29, 1)
	families := []template{
		{"three same extra", 0x0E008400, []field{q, u, f(22, 2), vm, f(11, 4), vn, vd}},
		{"sqrdmlah", 0x2E008400, []field{q, f(22, 2), vm, f(11, 1), vn, vd}},
		{"sdot, udot", 0x0E809400, []field{q, u, vm, vn, vd}},
		{"scalar three same extra", 0x5E008400, []field{u, f(22, 2), vm, f(11, 4), vn, vd}},
		{"sqrdmlah elem", 0x2F00D000, []field{q, f(22, 2), f(21, 1), f(20, 1), f(16, 4), f(13, 1), f(11, 1), vn, vd}},
		{"scalar sqrdmlah elem", 0x7F00D000, []field{f(22, 2), f(21, 1), f(20, 1), f(16, 4), f(13, 1), f(11, 1), vn, vd}},
		{"dot elem", 0x0F80E000, []field{q, u, f(21, 1), f(20, 1), f(16, 4), f(11, 1), vn, vd}},
	}
	d.runState(families, 3000, d.edgeState)
}
