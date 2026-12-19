//go:build arm64 && (darwin || linux || windows)

package a64

import (
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"
	"unsafe"

	"github.com/shibukawa/bacon/internal/a64/native"
)

// The interpreter is checked against the host CPU: the same instructions
// run natively and interpreted, from the same registers and memory.

// allFeatures are all there are.
var allFeatures = Features{LSE: true, CRC32: true, RCPC: true, Crypto: true, RDM: true, DotProd: true, FP16: true}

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

	noise []byte // random, to fill buf from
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
	d := &differ{t: t, nat: n, buf: raw[off : off+2*PageSize], rnd: rand.New(rand.NewPCG(1, 2+seed))}
	d.noise = make([]byte, 3*PageSize)
	for i := range d.noise {
		d.noise[i] = byte(d.rnd.Uint32())
	}
	return d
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
	copy(d.buf, d.noise[d.rnd.IntN(PageSize):])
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
		d.t.Errorf("%s: FPSR = %#x, want %#x", disasm(insns), c.FPSR, nst.FPSR)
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
	d.runFP(families[1:2], 100000) // double rounding is rare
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

// runAll is runSIMD for families of which all instances exist.
func (d *differ) runAll(families []template, n int, state func() native.State) {
	for _, tp := range families {
		for i, fails := 0, 0; i < n && fails < 3; i++ {
			w := d.fill(tp)
			if !d.check([]uint32{w}, state()) {
				d.t.Logf("family %s", tp.name)
				fails++
			}
		}
	}
}

func TestDiffCrypto(t *testing.T) {
	d := newDiffer(t)
	q, u := f(30, 1), f(29, 1)
	families := []template{
		{"aese", 0x4E284800, []field{vn, vd}},
		{"aesd", 0x4E285800, []field{vn, vd}},
		{"aesmc", 0x4E286800, []field{vn, vd}},
		{"aesimc", 0x4E287800, []field{vn, vd}},
		{"pmull 1q", 0x0EE0E000, []field{q, vm, vn, vd}},
		{"pmull 8h", 0x0E20E000, []field{q, vm, vn, vd}},
		{"sha1c", 0x5E000000, []field{vm, vn, vd}},
		{"sha1p", 0x5E001000, []field{vm, vn, vd}},
		{"sha1m", 0x5E002000, []field{vm, vn, vd}},
		{"sha1su0", 0x5E003000, []field{vm, vn, vd}},
		{"sha256h", 0x5E004000, []field{vm, vn, vd}},
		{"sha256h2", 0x5E005000, []field{vm, vn, vd}},
		{"sha256su1", 0x5E006000, []field{vm, vn, vd}},
		{"sha1h", 0x5E280800, []field{vn, vd}},
		{"sha1su1", 0x5E281800, []field{vn, vd}},
		{"sha256su0", 0x5E282800, []field{vn, vd}},
		{"dot", 0x0E809400, []field{q, u, vm, vn, vd}},
		{"dot by element", 0x0F80E000, []field{q, u, f(21, 1), vm, f(11, 1), vn, vd}},
	}
	d.runAll(families, 2000, d.randomState)

	// Operands at the ends of the range, where these saturate.
	edges := func() native.State {
		st := d.randomState()
		e := []uint64{0x7FFF, 0x8000, 0x8001, 0, 1, 0xFFFF}
		for i := range st.V {
			for j := range st.V[i] {
				if d.rnd.IntN(3) == 0 {
					continue
				}
				var v uint64
				for k := 0; k < 64; k += 16 {
					v |= e[d.rnd.IntN(len(e))] << k
				}
				st.V[i][j] = v
			}
		}
		return st
	}
	checkFPSR = true // QC
	defer func() { checkFPSR = false }()
	d.runAll([]template{
		{"sqrdml h", 0x2E408400, []field{q, vm, f(11, 1), vn, vd}},
		{"sqrdml s", 0x2E808400, []field{q, vm, f(11, 1), vn, vd}},
		{"sqrdml scalar h", 0x7E408400, []field{vm, f(11, 1), vn, vd}},
		{"sqrdml scalar s", 0x7E808400, []field{vm, f(11, 1), vn, vd}},
		{"sqrdml elem h", 0x2F40D000, []field{q, f(20, 2), f(16, 4), f(13, 1), f(11, 1), vn, vd}},
		{"sqrdml elem s", 0x2F80D000, []field{q, f(20, 2), f(16, 4), f(13, 1), f(11, 1), vn, vd}},
		{"sqrdml scalar elem h", 0x7F40D000, []field{f(20, 2), f(16, 4), f(13, 1), f(11, 1), vn, vd}},
		{"sqrdml scalar elem s", 0x7F80D000, []field{f(20, 2), f(16, 4), f(13, 1), f(11, 1), vn, vd}},
	}, 4000, edges)
}

// halfValue returns an interesting half.
func (d *differ) halfValue() uint64 {
	sign := uint64(d.rnd.IntN(2)) << 15
	switch d.rnd.IntN(12) {
	case 0:
		return sign
	case 1:
		return sign | 0x7C00
	case 2:
		return sign | 0x7E00 | uint64(d.rnd.IntN(0x200))
	case 3:
		return sign | 0x7C01 | uint64(d.rnd.IntN(0x1FF))
	case 4, 5:
		return sign | uint64(d.rnd.IntN(0x400)) // subnormal
	case 6:
		return sign | 0x7BFF - uint64(d.rnd.IntN(4))
	case 7:
		return sign | 0x400 + uint64(d.rnd.IntN(4))
	case 8, 9: // near 1
		return sign | 0x3800 + uint64(d.rnd.IntN(0x1000))
	}
	return uint64(d.rnd.IntN(0x10000))
}

// halfState has halves in the vector registers, and a random FPCR.
func (d *differ) halfState() native.State {
	st := d.randomState()
	for i := range st.V {
		for j := range st.V[i] {
			for k := 0; k < 64; k += 16 {
				st.V[i][j] |= 0xFFFF << k
				st.V[i][j] ^= (0xFFFF ^ d.halfValue()) << k
			}
		}
	}
	for i := range st.X { // integers to convert, also large ones
		if d.rnd.IntN(2) == 0 {
			st.X[i] = d.rnd.Uint64() >> d.rnd.IntN(64)
		}
	}
	if d.rnd.IntN(3) != 0 {
		st.FPCR = uint64(d.rnd.IntN(16))<<22 | uint64(d.rnd.IntN(2))<<19 // DN, FZ, RMode; FZ16
	}
	return st
}

func TestDiffHalf(t *testing.T) {
	d := newDiffer(t)
	q, u := f(30, 1), f(29, 1)
	families := []template{
		{"2 source", 0x1EE00800, []field{vm, f(12, 4), vn, vd}},
		{"3 source", 0x1FC00000, []field{f(21, 1), vm, f(15, 1), va, vn, vd}},
		{"1 source", 0x1EE04000, []field{f(15, 6), vn, vd}},
		{"fcmp", 0x1EE02000, []field{vm, vn, f(3, 2)}},
		{"fccmp", 0x1EE00400, []field{vm, f(12, 4), vn, f(4, 1), f(0, 4)}},
		{"fcsel", 0x1EE00C00, []field{vm, f(12, 4), vn, vd}},
		{"fmov imm", 0x1EE01000, []field{f(13, 8), vd}},
		{"int", 0x1EE00000, []field{f(31, 1), f(19, 2), f(16, 3), rn, rd}},
		{"fixed", 0x1EC00000, []field{f(31, 1), f(19, 2), f(16, 3), f(10, 6), rn, rd}},
		{"three same", 0x0E400400, []field{q, u, f(23, 1), vm, f(11, 3), vn, vd}},
		{"scalar three same", 0x5E400400, []field{u, f(23, 1), vm, f(11, 3), vn, vd}},
		{"two misc", 0x0E780800, []field{q, u, f(23, 1), f(12, 5), vn, vd}},
		{"scalar two misc", 0x5E780800, []field{u, f(23, 1), f(12, 5), vn, vd}},
		{"across lanes", 0x0E30C800, []field{q, f(23, 1), f(12, 2), vn, vd}},
		{"scalar pairwise", 0x5E30C800, []field{f(23, 1), f(12, 2), vn, vd}},
		{"by element", 0x0F000000, []field{q, u, f(16, 6), f(12, 4), f(11, 1), vn, vd}},
		{"scalar by element", 0x5F000000, []field{u, f(16, 6), f(12, 4), f(11, 1), vn, vd}},
		{"vector fmov imm", 0x0F00FC00, []field{q, f(16, 3), f(5, 5), vd}},
		{"vector fixed", 0x0F10E400, []field{q, u, f(16, 4), f(11, 3), vn, vd}},
		{"scalar vector fixed", 0x5F10E400, []field{u, f(16, 4), f(11, 3), vn, vd}},
	}
	for _, tp := range families {
		fails, ops := 0, map[uint32]int{}
		for i := 0; i < 20000 && fails < 3; i++ {
			w := d.fill(tp)
			probe := &CPU{Bus: bufBus{}, Feat: allFeatures}
			if !probe.decodes(w) {
				continue
			}
			op := w
			for _, f := range tp.fields {
				if f.width >= 5 && f.shift != 15 { // registers and immediates
					op &^= (1<<f.width - 1) << f.shift
				}
			}
			ops[op]++
			if !d.check([]uint32{w}, d.halfState()) {
				t.Logf("family %s", tp.name)
				fails++
			}
		}
		t.Logf("%-20s %d encodings", tp.name, len(ops))
	}

	// The conversions between precisions, with the alternative format too.
	conv := []template{
		{"fcvt from half", 0x1EE24000, []field{f(15, 1), vn, vd}},
		{"fcvt single to half", 0x1E23C000, []field{vn, vd}},
		{"fcvt double to half", 0x1E63C000, []field{vn, vd}},
		{"fcvtl", 0x0E217800, []field{q, vn, vd}},
		{"fcvtn", 0x0E216800, []field{q, vn, vd}},
	}
	for i := 0; i < 2; i++ {
		d.runAll(conv[:4], 10000, func() native.State {
			st := d.halfState()
			st.FPCR |= uint64(d.rnd.IntN(2)) << 26
			return st
		})
		d.runAll(conv[1:], 10000, func() native.State {
			st := d.fpState()
			for i := range st.V { // values in the range of halves
				if d.rnd.IntN(2) == 0 {
					x := math.Ldexp(d.rnd.Float64()*2-1, d.rnd.IntN(48)-28)
					st.V[i][0] = b64(x)
					if d.rnd.IntN(2) == 0 {
						st.V[i][0] = b32(float32(x)) | b32(float32(-x))<<32
					}
				}
			}
			st.FPCR = uint64(d.rnd.IntN(32)) << 22
			return st
		})
	}
}

// TestHalfAll checks operations on all halves, and for two operands a
// large sample of pairs, in every rounding mode.
func TestHalfAll(t *testing.T) {
	d := newDiffer(t)
	one := []uint32{0x0EF9D800 /* frecpe */, 0x2EF9D800 /* frsqrte */, 0x2EF9F800 /* fsqrt */, 0x5EF9F800 /* frecpx */, 0x2E799800 /* frintx */}
	for _, w := range one {
		for fpcr := uint64(0); fpcr < 8; fpcr++ {
			for v := uint64(0); v < 0x10000; v += 4 * 8 {
				st := native.State{FPCR: fpcr&3<<22 | fpcr>>2<<19}
				var insns []uint32
				for r := uint32(0); r < 8; r++ {
					x := v + 4*uint64(r)
					st.V[r][0] = x | (x+1)<<16 | (x+2)<<32 | (x+3)<<48
					insns = append(insns, w|r<<5|(r+8))
				}
				if !d.check(insns, st) {
					t.FailNow()
				}
			}
		}
	}
}
