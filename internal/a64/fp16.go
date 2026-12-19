package a64

import (
	"math"
	"math/bits"
)

// Half precision (FEAT_FP16, and the conversions that all CPUs have).
// Values are computed as float64 and then rounded once. That is exact:
// sums and products of halves fit in a float64, quotients and square roots
// are never close enough to where a half's rounding changes to be rounded
// onto it, and the fused operations round to odd first.
//
// Unlike single and double precision (see fp.go), this follows FPCR: the
// rounding mode, DN, FZ16, and AHP for conversions. The exception flags of
// FPSR are not set here either.

// hfp is half-precision arithmetic under an FPCR.
type hfp uint64

func (c *CPU) half() hfp { return hfp(c.FPCR) }

func (h hfp) ahp() bool     { return h>>26&1 != 0 }
func (h hfp) dn() bool      { return h>>25&1 != 0 }
func (h hfp) fz() bool      { return h>>24&1 != 0 }
func (h hfp) rmode() uint32 { return uint32(h >> 22 & 3) } // one of fpRound's modes
func (h hfp) fz16() bool    { return h>>19&1 != 0 }

const (
	hSign = 0x8000
	hInf  = 0x7C00
	hMax  = 0x7BFF
)

func hIsNaN(v uint64) bool  { return v&0x7FFF > hInf }
func hIsSNaN(v uint64) bool { return hIsNaN(v) && v&0x200 == 0 }
func hIsInf(v uint64) bool  { return v&0x7FFF == hInf }
func hIsZero(v uint64) bool { return v&0x7FFF == 0 }

// in is an operand: with FZ16, denormals are zeros.
func (h hfp) in(v uint64) uint64 {
	if h.fz16() && v&hInf == 0 {
		return v & hSign
	}
	return v & 0xFFFF
}

// nan is the result for an operand that is a NaN.
func (h hfp) nan(v uint64) uint64 {
	if h.dn() {
		return defaultNaN16
	}
	return v | 0x200
}

// nans is the result if there are NaNs among the operands.
func (h hfp) nans(a, b uint64) (uint64, bool) {
	switch {
	case hIsSNaN(a):
		return h.nan(a), true
	case hIsSNaN(b):
		return h.nan(b), true
	case hIsNaN(a):
		return h.nan(a), true
	case hIsNaN(b):
		return h.nan(b), true
	}
	return 0, false
}

// hval is the value of a half that is not a NaN.
func hval(v uint64) float64 {
	exp, frac := v>>10&31, v&0x3FF
	var f float64
	switch exp {
	case 0:
		f = float64(frac) * 0x1p-24
	case 31:
		f = math.Inf(1)
	default:
		f = f64((exp+1023-15)<<52 | frac<<42)
	}
	if v&hSign != 0 {
		return -f
	}
	return f
}

// roundUp reports whether mode rounds magnitudes away from zero.
func roundUp(mode uint32, neg bool) bool { return mode == 1 && !neg || mode == 2 && neg }

// hround rounds x, not a NaN, to a half. With ahp (the alternative format)
// there are no infinities, and the largest exponent is one of numbers.
func hround(x float64, mode uint32, ahp bool) uint64 {
	var sign uint64
	neg := math.Signbit(x)
	if neg {
		sign = hSign
		x = -x
	}
	if x == 0 {
		return sign
	}
	max := 65504.0
	if ahp {
		max = 131008
	}
	if x >= 2*max {
		switch {
		case ahp:
			return sign | 0x7FFF
		case math.IsInf(x, 0) || mode == 0 || roundUp(mode, neg):
			return sign | hInf
		}
		return sign | hMax
	}
	if x < 0x1p-30 {
		x = 0x1p-30 // how small does not matter, only that it is not zero
	}
	exp := int(b64(x)>>52) - 1023
	if exp < -14 {
		exp = -14
	}
	// The last bit of the result is worth 1 in m.
	m := x * f64(uint64(10-exp+1023)<<52)
	switch {
	case mode == 0:
		m = math.RoundToEven(m)
	case roundUp(mode, neg):
		m = math.Ceil(m)
	default:
		m = math.Floor(m)
	}
	r := uint64(exp+14)<<10 + uint64(m) // m's carry goes to the exponent
	switch {
	case ahp:
		return sign | min(r, 0x7FFF)
	case r < hInf:
		return sign | r
	case mode == 0 || roundUp(mode, neg):
		return sign | hInf
	}
	return sign | hMax
}

// out rounds the result of an operation.
func (h hfp) out(x float64) uint64 {
	if h.fz16() && math.Abs(x) < 0x1p-14 {
		x = math.Copysign(0, x)
	}
	return hround(x, h.rmode(), false)
}

// outSum rounds x, the sum of a and b. An exact zero from numbers of
// different signs is +0, or -0 when rounding towards minus infinity.
func (h hfp) outSum(x, a, b float64) uint64 {
	if x == 0 && math.Signbit(a) != math.Signbit(b) {
		if h.rmode() == 2 {
			return hSign
		}
		return 0
	}
	return h.out(x)
}

func (h hfp) add(a, b uint64) uint64 {
	a, b = h.in(a), h.in(b)
	if r, ok := h.nans(a, b); ok {
		return r
	}
	return h.addVals(hval(a), hval(b))
}

func (h hfp) sub(a, b uint64) uint64 {
	a, b = h.in(a), h.in(b)
	if r, ok := h.nans(a, b); ok {
		return r
	}
	return h.addVals(hval(a), -hval(b))
}

func (h hfp) addVals(x, y float64) uint64 {
	s := x + y
	if s != s { // infinities of different signs
		return defaultNaN16
	}
	return h.outSum(s, x, y)
}

func hInfZero(a, b uint64) bool {
	return hIsInf(a) && hIsZero(b) || hIsZero(a) && hIsInf(b)
}

// mul is FMUL or, extended, FMULX, for which inf * 0 is 2.
func (h hfp) mul(a, b uint64, extended bool) uint64 {
	a, b = h.in(a), h.in(b)
	if r, ok := h.nans(a, b); ok {
		return r
	}
	if hInfZero(a, b) {
		if extended {
			return (a^b)&hSign | 0x4000
		}
		return defaultNaN16
	}
	return h.out(hval(a) * hval(b))
}

func (h hfp) div(a, b uint64) uint64 {
	a, b = h.in(a), h.in(b)
	if r, ok := h.nans(a, b); ok {
		return r
	}
	q := hval(a) / hval(b)
	if q != q {
		return defaultNaN16
	}
	return h.out(q)
}

func (h hfp) sqrt(a uint64) uint64 {
	a = h.in(a)
	switch {
	case hIsNaN(a):
		return h.nan(a)
	case hIsZero(a):
		return a
	case a&hSign != 0:
		return defaultNaN16
	}
	return h.out(math.Sqrt(hval(a)))
}

// oddSum is x + y, both finite, rounded to odd: if the sum is not exact,
// its last bit is 1, so that rounding it again gives what rounding the
// exact sum would.
func oddSum(x, y float64) float64 {
	s := x + y
	t := s - x
	e := (x - (s - t)) + (y - t) // s + e is exact
	if e != 0 && b64(s)&1 == 0 {
		if (e > 0) == (s > 0) {
			return f64(b64(s) + 1)
		}
		return f64(b64(s) - 1)
	}
	return s
}

// fused is (a + x*y) * scale; not for inf * 0.
func (h hfp) fused(a, x, y, scale float64) uint64 {
	p := x * y // exact
	if math.IsInf(p, 0) || math.IsInf(a, 0) {
		return h.addVals(p, a)
	}
	return h.outSum(oddSum(p, a)*scale, p, a)
}

// mulAdd is a + n*m.
func (h hfp) mulAdd(a, n, m uint64) uint64 {
	a, n, m = h.in(a), h.in(n), h.in(m)
	switch {
	case hIsSNaN(a):
		return h.nan(a)
	case hIsSNaN(n):
		return h.nan(n)
	case hIsSNaN(m):
		return h.nan(m)
	case hInfZero(n, m): // invalid even if a is a NaN
		return defaultNaN16
	case hIsNaN(a):
		return h.nan(a)
	case hIsNaN(n):
		return h.nan(n)
	case hIsNaN(m):
		return h.nan(m)
	}
	return h.fused(hval(a), hval(n), hval(m), 1)
}

// step is FRECPS, 2 - a*b, or FRSQRTS, (3 - a*b) / 2.
func (h hfp) step(a, b uint64, rsqrt bool) uint64 {
	a, b = h.in(a^hSign), h.in(b)
	if r, ok := h.nans(a, b); ok {
		return r
	}
	if rsqrt {
		if hInfZero(a, b) {
			return 0x3E00 // 1.5
		}
		return h.fused(3, hval(a), hval(b), 0.5)
	}
	if hInfZero(a, b) {
		return 0x4000 // 2
	}
	return h.fused(2, hval(a), hval(b), 1)
}

// minMax is FMAX, FMIN or, num, FMAXNM, FMINNM.
func (h hfp) minMax(a, b uint64, min, num bool) uint64 {
	a, b = h.in(a), h.in(b)
	if num { // a quiet NaN loses against a number
		if hIsNaN(a) && !hIsSNaN(a) && !hIsNaN(b) {
			return h.minMax(b, b, min, false)
		}
		if hIsNaN(b) && !hIsSNaN(b) && !hIsNaN(a) {
			return h.minMax(a, a, min, false)
		}
	}
	if r, ok := h.nans(a, b); ok {
		return r
	}
	// Integers in the order of the values, with -0 below +0.
	key := func(v uint64) int64 {
		if v&hSign != 0 {
			return -int64(v&0x7FFF) - 1
		}
		return int64(v)
	}
	if (key(a) < key(b)) == min {
		return a
	}
	return b
}

// cmp compares as fpCmp does: 0 ==, 1 >=, 2 >, 3 <=, 4 <.
func (h hfp) cmp(a, b uint64, op int) bool {
	a, b = h.in(a), h.in(b)
	if hIsNaN(a) || hIsNaN(b) {
		return false
	}
	return fpCmp(ftDouble, b64(hval(a)), b64(hval(b)), op)
}

// compare returns NZCV for FCMP.
func (h hfp) compare(a, b uint64) uint64 {
	a, b = h.in(a), h.in(b)
	if hIsNaN(a) || hIsNaN(b) {
		return 0x3 << 28
	}
	return fpCompare(ftDouble, b64(hval(a)), b64(hval(b)))
}

// roundInt is FRINT* in one of fpRound's modes.
func (h hfp) roundInt(a uint64, mode uint32) uint64 {
	a = h.in(a)
	if hIsNaN(a) {
		return h.nan(a)
	}
	if hIsInf(a) {
		return a
	}
	return hround(roundMode(hval(a), mode), 0, false) | a&hSign
}

// toInt converts to an integer, as fpToInt.
func (h hfp) toInt(a uint64, mode uint32, unsigned bool, n, fbits uint32) uint64 {
	a = h.in(a)
	if hIsNaN(a) {
		return 0
	}
	return fpToInt(ftDouble, b64(hval(a)), mode, unsigned, n, fbits)
}

// fromInt converts an integer, as intToFP.
func (h hfp) fromInt(v uint64, unsigned bool, n, fbits uint32) uint64 {
	v &= ones(n)
	neg := false
	if !unsigned && v>>(n-1) != 0 {
		neg = true
		v = -signExtend(v, n)
	}
	// Round to odd if a float64 cannot hold it.
	if l := bits.Len64(v); l > 53 {
		drop := uint(l - 53)
		sticky := b2u64(v&(1<<drop-1) != 0)
		v = (v>>drop | sticky) << drop
	}
	x := math.Ldexp(float64(v), -int(fbits))
	if neg {
		x = -x
	}
	return h.out(x)
}

// recipEstimate is FRECPE.
func (h hfp) recipEstimate(a uint64) uint64 {
	a = h.in(a)
	sign, abs := a&hSign, a&^hSign
	switch {
	case hIsNaN(a):
		return h.nan(a)
	case hIsInf(a):
		return sign
	case abs == 0:
		return sign | hInf
	case abs < 0x100: // below 2^-16, the reciprocal overflows
		return hround(math.Copysign(0x1p20, hval(a)), h.rmode(), false)
	case h.fz16() && abs >= 0x7400: // from 2^14, it is a denormal
		return sign
	}
	frac, exp := (abs&0x3FF)<<42, int64(abs>>10)
	if exp == 0 {
		if frac>>51&1 == 0 {
			exp = -1
			frac = frac << 2 & (1<<52 - 1)
		} else {
			frac = frac << 1 & (1<<52 - 1)
		}
	}
	rexp := 29 - exp
	frac = (recipEstimate(1<<8|frac>>44) & 0xFF) << 44
	if rexp == 0 {
		frac = 1<<51 | frac>>1
	} else if rexp == -1 {
		frac = 1<<50 | frac>>2
		rexp = 0
	}
	return sign | uint64(rexp)<<10 | frac>>42
}

// rsqrtEstimate is FRSQRTE.
func (h hfp) rsqrtEstimate(a uint64) uint64 {
	a = h.in(a)
	switch {
	case hIsNaN(a):
		return h.nan(a)
	case hIsZero(a):
		return a | hInf
	case a&hSign != 0:
		return defaultNaN16
	case hIsInf(a):
		return 0
	}
	frac, exp := (a&0x3FF)<<42, int64(a>>10)
	if exp == 0 {
		for frac>>51&1 == 0 {
			frac <<= 1
			exp--
		}
		frac = frac << 1 & (1<<52 - 1)
	}
	scaled := 1<<8 | frac>>44
	if exp&1 != 0 {
		scaled = 1<<7 | frac>>45
	}
	return uint64(floorDiv(44-exp, 2))<<10 | (recipSqrtEstimate(scaled)&0xFF)<<2
}

// recpX is FRECPX.
func (h hfp) recpX(a uint64) uint64 {
	a = h.in(a)
	if hIsNaN(a) {
		return h.nan(a)
	}
	exp := ^(a >> 10) & 31
	if exp == 31 {
		exp = 30
	}
	return a&hSign | exp<<10
}

// Conversions between precisions. FZ16 does not matter to them.

// fromHalf converts to ft, single or double.
func (h hfp) fromHalf(ft uint32, v uint64) uint64 {
	var d uint64
	switch {
	case v>>10&31 == 31 && h.ahp():
		d = v>>15&1<<63 | (16+1023)<<52 | v&0x3FF<<42
	case hIsNaN(v):
		d = defaultNaN64
		if !h.dn() {
			d |= v>>15&1<<63 | v&0x1FF<<42
		}
		if ft == ftSingle {
			return d>>63<<31 | defaultNaN32 | d>>29&0x3FFFFF
		}
		return d
	default:
		d = b64(hval(v))
	}
	if ft == ftSingle {
		return b32(float32(f64(d)))
	}
	return d
}

// toHalf converts from ft, single or double.
func (h hfp) toHalf(ft uint32, v uint64) uint64 {
	sign, payload := v>>63<<15, v>>42&0x1FF
	denormal := v>>52&0x7FF == 0
	if ft == ftSingle {
		sign, payload = v>>31&1<<15, v>>13&0x1FF
		denormal = v>>23&0xFF == 0
	}
	if isNaN(ft, v) {
		switch {
		case h.ahp():
			return sign
		case h.dn():
			return defaultNaN16
		}
		return sign | defaultNaN16 | payload
	}
	if denormal && h.fz() {
		return sign
	}
	x := f64(v)
	if ft == ftSingle {
		x = float64(f32(v))
	}
	return hround(x, h.rmode(), h.ahp())
}

// The instruction groups.

// fpScalarHalf executes the scalar instructions on halves.
func (c *CPU) fpScalarHalf(insn uint32) bool {
	if !c.Feat.FP16 {
		return c.undefined(insn)
	}
	if insn>>24&1 == 0 && (insn>>21&1 == 0 || insn>>10&63 == 0) {
		return c.fpIntHalf(insn)
	}
	if insn>>31 != 0 {
		return c.undefined(insn)
	}
	h := c.half()
	rd, rn, rm := insn&31, insn>>5&31, insn>>16&31
	n, m := c.V[rn][0]&0xFFFF, c.V[rm][0]&0xFFFF
	if insn>>24&1 != 0 { // 3 source: as in fpScalar
		a := c.V[insn>>10&31][0] & 0xFFFF
		op := insn>>21&1<<1 | insn>>15&1
		if op == 1 || op == 2 {
			n ^= hSign
		}
		if op >= 2 {
			a ^= hSign
		}
		c.setV(rd, h.mulAdd(a, n, m))
		c.PC += 4
		return true
	}
	switch {
	case insn>>10&3 == 1: // FCCMP, FCCMPE
		if holds(insn>>12&15, c.NZCV) {
			c.NZCV = h.compare(n, m)
		} else {
			c.NZCV = uint64(insn&15) << 28
		}
	case insn>>10&3 == 2: // 2 source
		var r uint64
		switch insn >> 12 & 15 {
		case 0:
			r = h.mul(n, m, false)
		case 1:
			r = h.div(n, m)
		case 2:
			r = h.add(n, m)
		case 3:
			r = h.sub(n, m)
		case 4, 5, 6, 7: // FMAX, FMIN, FMAXNM, FMINNM
			r = h.minMax(n, m, insn>>12&1 != 0, insn>>13&1 != 0)
		case 8:
			r = h.mul(n, m, false) ^ hSign
		default:
			return c.undefined(insn)
		}
		c.setV(rd, r)
	case insn>>10&3 == 3: // FCSEL
		if !holds(insn>>12&15, c.NZCV) {
			n = m
		}
		c.setV(rd, n)
	case insn>>10&7 == 4: // FMOV (immediate)
		if rn != 0 {
			return c.undefined(insn)
		}
		c.setV(rd, vfpExpandImm(insn>>13&0xFF, ftHalf))
	case insn>>10&15 == 8: // FCMP, FCMPE
		if insn>>14&3 != 0 || insn&7 != 0 {
			return c.undefined(insn)
		}
		if insn>>3&1 != 0 {
			m = 0
		}
		c.NZCV = h.compare(n, m)
	case insn>>10&31 == 16: // 1 source
		var r uint64
		switch opc := insn >> 15 & 63; opc {
		case 0:
			r = n
		case 1:
			r = n &^ hSign
		case 2:
			r = n ^ hSign
		case 3:
			r = h.sqrt(n)
		case 8, 9, 10, 11, 12:
			r = h.roundInt(n, opc-8)
		case 14, 15:
			r = h.roundInt(n, h.rmode())
		default:
			return c.undefined(insn)
		}
		c.setV(rd, r)
	default:
		return c.undefined(insn)
	}
	c.PC += 4
	return true
}

// fpIntHalf converts between halves and integers or fixed point.
func (c *CPU) fpIntHalf(insn uint32) bool {
	h := c.half()
	sf := insn>>31 != 0
	rmode, opc := insn>>19&3, insn>>16&7
	rd, rn := insn&31, insn>>5&31
	n := uint32(32)
	if sf {
		n = 64
	}
	fbits := uint32(0)
	if insn>>21&1 == 0 { // fixed point: only SCVTF, UCVTF and FCVTZ[SU]
		scale := insn >> 10 & 63
		if !sf && scale < 32 || !(rmode == 0 && opc&6 == 2 || rmode == 3 && opc < 2) {
			return c.undefined(insn)
		}
		fbits = 64 - scale
	}
	if rmode != 0 && opc >= 2 {
		return c.undefined(insn)
	}
	switch opc {
	case 6: // FMOV
		c.setR(rd, c.V[rn][0]&0xFFFF, sf)
	case 7:
		c.setV(rd, c.x(rn)&0xFFFF)
	case 2, 3: // SCVTF, UCVTF
		c.setV(rd, h.fromInt(c.x(rn), opc == 3, n, fbits))
	default: // FCVT[NPMZA][SU]
		mode := rmode
		if opc >= 4 {
			mode = 4
		}
		c.setR(rd, h.toInt(c.V[rn][0], mode, opc&1 != 0, n, fbits), sf)
	}
	c.PC += 4
	return true
}

func hmask(t bool) uint64 {
	if t {
		return 0xFFFF
	}
	return 0
}

// halfLanes is how many halves an instruction works on.
func halfLanes(insn uint32, scalar bool) int {
	switch {
	case scalar:
		return 1
	case insn>>30&1 != 0:
		return 8
	}
	return 4
}

// threeSameHalf executes the vector instructions with three registers.
func (c *CPU) threeSameHalf(insn uint32, scalar bool) bool {
	if !c.Feat.FP16 {
		return c.undefined(insn)
	}
	h := c.half()
	rm, rn, rd := insn>>16&31, insn>>5&31, insn&31
	a2 := insn>>23&1 != 0
	// The bits U and a, and the opcode.
	op := insn>>29&1<<4 | insn>>23&1<<3 | insn>>11&7
	if scalar {
		switch op {
		case 0x03, 0x04, 0x07, 0x0F, 0x14, 0x15, 0x1A, 0x1C, 0x1D:
		default:
			return c.undefined(insn)
		}
	}
	n := halfLanes(insn, scalar)
	a, b, d := c.get(rn, 16, n), c.get(rm, 16, n), c.get(rd, 16, n)
	switch op {
	case 0x10, 0x18, 0x12, 0x16, 0x1E: // pairwise
		var cat lanes
		copy(cat[:n], a[:n])
		copy(cat[n:], b[:n])
		for i := 0; i < n; i++ {
			a[i], b[i] = cat[2*i], cat[2*i+1]
		}
	}
	var r lanes
	for i := 0; i < n; i++ {
		x, y := a[i], b[i]
		switch op {
		case 0x00, 0x08, 0x10, 0x18: // FMAXNM, FMINNM, FMAXNMP, FMINNMP
			r[i] = h.minMax(x, y, a2, true)
		case 0x06, 0x0E, 0x16, 0x1E: // FMAX, FMIN, FMAXP, FMINP
			r[i] = h.minMax(x, y, a2, false)
		case 0x01: // FMLA
			r[i] = h.mulAdd(d[i], x, y)
		case 0x09: // FMLS
			r[i] = h.mulAdd(d[i], x^hSign, y)
		case 0x02, 0x12: // FADD, FADDP
			r[i] = h.add(x, y)
		case 0x0A: // FSUB
			r[i] = h.sub(x, y)
		case 0x1A: // FABD
			r[i] = h.sub(x, y) &^ hSign
		case 0x03: // FMULX
			r[i] = h.mul(x, y, true)
		case 0x13: // FMUL
			r[i] = h.mul(x, y, false)
		case 0x17: // FDIV
			r[i] = h.div(x, y)
		case 0x07, 0x0F: // FRECPS, FRSQRTS
			r[i] = h.step(x, y, a2)
		case 0x04: // FCMEQ
			r[i] = hmask(h.cmp(x, y, 0))
		case 0x14: // FCMGE
			r[i] = hmask(h.cmp(x, y, 1))
		case 0x1C: // FCMGT
			r[i] = hmask(h.cmp(x, y, 2))
		case 0x15: // FACGE
			r[i] = hmask(h.cmp(x&^hSign, y&^hSign, 1))
		case 0x1D: // FACGT
			r[i] = hmask(h.cmp(x&^hSign, y&^hSign, 2))
		default:
			return c.undefined(insn)
		}
	}
	c.put(rd, 16, n, &r)
	c.PC += 4
	return true
}

// twoMiscHalf executes the vector instructions with two registers.
func (c *CPU) twoMiscHalf(insn uint32, scalar bool) bool {
	if !c.Feat.FP16 {
		return c.undefined(insn)
	}
	h := c.half()
	rn, rd := insn>>5&31, insn&31
	u := insn>>29&1 != 0
	// The bits U and a, and the opcode.
	op := insn>>29&1<<6 | insn>>23&1<<5 | insn>>12&31
	const frecpx = 0x3F
	if scalar {
		switch op & 0x1F {
		case 0x0F, 0x18, 0x19, 0x1F:
			if op != frecpx {
				return c.undefined(insn)
			}
		}
	} else if op == frecpx {
		return c.undefined(insn)
	}
	n := halfLanes(insn, scalar)
	a := c.get(rn, 16, n)
	var r lanes
	for i := 0; i < n; i++ {
		x := a[i]
		switch op {
		case 0x2C: // FCMGT #0
			r[i] = hmask(h.cmp(x, 0, 2))
		case 0x6C: // FCMGE #0
			r[i] = hmask(h.cmp(x, 0, 1))
		case 0x2D: // FCMEQ #0
			r[i] = hmask(h.cmp(x, 0, 0))
		case 0x6D: // FCMLE #0
			r[i] = hmask(h.cmp(x, 0, 3))
		case 0x2E: // FCMLT #0
			r[i] = hmask(h.cmp(x, 0, 4))
		case 0x2F: // FABS
			r[i] = x &^ hSign
		case 0x6F: // FNEG
			r[i] = x ^ hSign
		case 0x18: // FRINTN
			r[i] = h.roundInt(x, 0)
		case 0x38: // FRINTP
			r[i] = h.roundInt(x, 1)
		case 0x19: // FRINTM
			r[i] = h.roundInt(x, 2)
		case 0x39: // FRINTZ
			r[i] = h.roundInt(x, 3)
		case 0x58: // FRINTA
			r[i] = h.roundInt(x, 4)
		case 0x59, 0x79: // FRINTX, FRINTI
			r[i] = h.roundInt(x, h.rmode())
		case 0x1A, 0x5A: // FCVTN[SU]
			r[i] = h.toInt(x, 0, u, 16, 0)
		case 0x3A, 0x7A: // FCVTP[SU]
			r[i] = h.toInt(x, 1, u, 16, 0)
		case 0x1B, 0x5B: // FCVTM[SU]
			r[i] = h.toInt(x, 2, u, 16, 0)
		case 0x3B, 0x7B: // FCVTZ[SU]
			r[i] = h.toInt(x, 3, u, 16, 0)
		case 0x1C, 0x5C: // FCVTA[SU]
			r[i] = h.toInt(x, 4, u, 16, 0)
		case 0x1D, 0x5D: // SCVTF, UCVTF
			r[i] = h.fromInt(x, u, 16, 0)
		case 0x3D: // FRECPE
			r[i] = h.recipEstimate(x)
		case 0x7D: // FRSQRTE
			r[i] = h.rsqrtEstimate(x)
		case 0x7F: // FSQRT
			r[i] = h.sqrt(x)
		case frecpx:
			r[i] = h.recpX(x)
		default:
			return c.undefined(insn)
		}
	}
	c.put(rd, 16, n, &r)
	c.PC += 4
	return true
}

// acrossHalf executes FMAXNMV, FMINNMV, FMAXV and FMINV.
func (c *CPU) acrossHalf(insn uint32) bool {
	if !c.Feat.FP16 || insn>>22&1 != 0 {
		return c.undefined(insn)
	}
	h := c.half()
	n := halfLanes(insn, false)
	a := c.get(insn>>5&31, 16, n)
	for ; n > 1; n /= 2 { // pairwise, as a tree
		for i := 0; i < n/2; i++ {
			a[i] = h.minMax(a[2*i], a[2*i+1], insn>>23&1 != 0, insn>>12&3 == 0)
		}
	}
	c.setV(insn&31, a[0])
	c.PC += 4
	return true
}

// pairHalf executes FMAXNMP, FMINNMP, FADDP, FMAXP and FMINP (scalar).
func (c *CPU) pairHalf(insn uint32) bool {
	if !c.Feat.FP16 || insn>>22&1 != 0 {
		return c.undefined(insn)
	}
	h := c.half()
	v := c.V[insn>>5&31][0]
	x, y := v&0xFFFF, v>>16&0xFFFF
	min := insn>>23&1 != 0
	var r uint64
	switch insn >> 12 & 31 {
	case 0x0C:
		r = h.minMax(x, y, min, true)
	case 0x0D:
		if min {
			return c.undefined(insn)
		}
		r = h.add(x, y)
	case 0x0F:
		r = h.minMax(x, y, min, false)
	default:
		return c.undefined(insn)
	}
	c.setV(insn&31, r)
	c.PC += 4
	return true
}

// byElementHalf executes FMLA, FMLS, FMUL and FMULX by element.
func (c *CPU) byElementHalf(insn uint32, scalar bool) bool {
	if !c.Feat.FP16 || insn>>22&3 != 0 {
		return c.undefined(insn)
	}
	h := c.half()
	rn, rd := insn>>5&31, insn&31
	n := halfLanes(insn, scalar)
	b := c.elem(insn>>16&15, int(insn>>11&1<<2|insn>>20&3), 16) // H:L:M
	a, d := c.get(rn, 16, n), c.get(rd, 16, n)
	var r lanes
	for i := 0; i < n; i++ {
		switch insn >> 12 & 15 {
		case 1:
			r[i] = h.mulAdd(d[i], a[i], b)
		case 5:
			r[i] = h.mulAdd(d[i], a[i]^hSign, b)
		default:
			r[i] = h.mul(a[i], b, insn>>29&1 != 0)
		}
	}
	c.put(rd, 16, n, &r)
	c.PC += 4
	return true
}
