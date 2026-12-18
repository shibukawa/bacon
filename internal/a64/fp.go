package a64

import (
	"math"
	"math/bits"
)

// Scalar floating point. Arithmetic is done with Go's float32 and float64,
// which the arm64 compiler turns into the same instructions, so NaN
// propagation matches the hardware's. Only the default rounding mode
// (to nearest) is implemented; FPCR.RMode, FZ and DN are ignored, and the
// cumulative exception flags of FPSR are not set.

// fpType: 0 single, 1 double, 3 half.
const (
	ftSingle = 0
	ftDouble = 1
	ftHalf   = 3
)

func f32(v uint64) float32              { return math.Float32frombits(uint32(v)) }
func f64(v uint64) float64              { return math.Float64frombits(v) }
func b32(f float32) uint64              { return uint64(math.Float32bits(f)) }
func b64(f float64) uint64              { return math.Float64bits(f) }
func (c *CPU) setV(rd uint32, v uint64) { c.V[rd] = [2]uint64{v, 0} }

// The default NaNs.
const (
	defaultNaN32 = 0x7FC00000
	defaultNaN64 = 0x7FF8000000000000
	defaultNaN16 = 0x7E00
)

// fpOp applies a two-operand operation in single or double precision.
func fpOp(ft uint32, a, b uint64, op func(x, y float64) float64, op32 func(x, y float32) float32) uint64 {
	if ft == ftSingle {
		return b32(op32(f32(a), f32(b)))
	}
	return b64(op(f64(a), f64(b)))
}

func isNaN32(v uint64) bool { return v&0x7F800000 == 0x7F800000 && v&0x7FFFFF != 0 }
func isNaN64(v uint64) bool {
	return v&0x7FF0000000000000 == 0x7FF0000000000000 && v&0xFFFFFFFFFFFFF != 0
}
func isSNaN32(v uint64) bool { return isNaN32(v) && v&0x400000 == 0 }
func isSNaN64(v uint64) bool { return isNaN64(v) && v&0x8000000000000 == 0 }

func isNaN(ft uint32, v uint64) bool {
	if ft == ftSingle {
		return isNaN32(v)
	}
	return isNaN64(v)
}

func isSNaN(ft uint32, v uint64) bool {
	if ft == ftSingle {
		return isSNaN32(v)
	}
	return isSNaN64(v)
}

func quiet(ft uint32, v uint64) uint64 {
	if ft == ftSingle {
		return v | 0x400000
	}
	return v | 0x8000000000000
}

// nanResult is FPProcessNaNs: the NaN an operation on a and b returns, if
// either is one.
func nanResult(ft uint32, a, b uint64) (uint64, bool) {
	switch {
	case isSNaN(ft, a):
		return quiet(ft, a), true
	case isSNaN(ft, b):
		return quiet(ft, b), true
	case isNaN(ft, a):
		return a, true
	case isNaN(ft, b):
		return b, true
	}
	return 0, false
}

func signBit(ft uint32, v uint64) bool {
	if ft == ftSingle {
		return v>>31&1 != 0
	}
	return v>>63 != 0
}

func isZero(ft uint32, v uint64) bool {
	if ft == ftSingle {
		return v&0x7FFFFFFF == 0
	}
	return v&^(1<<63) == 0
}

// fpMax and fpMin follow FPMax/FPMin: NaNs propagate; +0 > -0.
func fpMax(ft uint32, a, b uint64, num bool) uint64 {
	if num {
		// FMAXNM: a quiet NaN loses against a number.
		an, bn := isNaN(ft, a) && !isSNaN(ft, a), isNaN(ft, b) && !isSNaN(ft, b)
		if an && !bn && !isNaN(ft, b) {
			return b
		}
		if bn && !an && !isNaN(ft, a) {
			return a
		}
	}
	if r, ok := nanResult(ft, a, b); ok {
		return r
	}
	if isZero(ft, a) && isZero(ft, b) {
		if signBit(ft, a) && signBit(ft, b) {
			return a
		}
		if signBit(ft, a) {
			return b
		}
		return a
	}
	if fpLess(ft, a, b) {
		return b
	}
	return a
}

func fpMin(ft uint32, a, b uint64, num bool) uint64 {
	if num {
		an, bn := isNaN(ft, a) && !isSNaN(ft, a), isNaN(ft, b) && !isSNaN(ft, b)
		if an && !bn && !isNaN(ft, b) {
			return b
		}
		if bn && !an && !isNaN(ft, a) {
			return a
		}
	}
	if r, ok := nanResult(ft, a, b); ok {
		return r
	}
	if isZero(ft, a) && isZero(ft, b) {
		if signBit(ft, a) {
			return a
		}
		return b
	}
	if fpLess(ft, a, b) {
		return a
	}
	return b
}

func fpLess(ft uint32, a, b uint64) bool {
	if ft == ftSingle {
		return f32(a) < f32(b)
	}
	return f64(a) < f64(b)
}

// fpCompare returns NZCV for FCMP.
func fpCompare(ft uint32, a, b uint64) uint64 {
	var x, y float64
	if ft == ftSingle {
		x, y = float64(f32(a)), float64(f32(b))
	} else {
		x, y = f64(a), f64(b)
	}
	switch {
	case x != x || y != y:
		return 0x3 << 28
	case x == y:
		return 0x6 << 28
	case x < y:
		return 0x8 << 28
	default:
		return 0x2 << 28
	}
}

// fpRound rounds to an integral value in the given mode: 0 to nearest
// even, 1 towards +inf, 2 towards -inf, 3 towards zero, 4 to nearest away.
func fpRound(ft uint32, v uint64, mode uint32) uint64 {
	if isNaN(ft, v) {
		if isSNaN(ft, v) {
			return quiet(ft, v)
		}
		return v
	}
	if ft == ftSingle {
		x := float64(f32(v))
		r := roundMode(x, mode)
		return b32(float32(r)) | v&(1<<31) // keep the sign of zero
	}
	x := f64(v)
	return b64(roundMode(x, mode)) | v&(1<<63)
}

func roundMode(x float64, mode uint32) float64 {
	switch mode {
	case 0:
		return math.RoundToEven(x)
	case 1:
		return math.Ceil(x)
	case 2:
		return math.Floor(x)
	case 3:
		return math.Trunc(x)
	default:
		return math.Round(x)
	}
}

// fpToInt converts to a signed or unsigned integer of n bits, rounding in
// mode (as fpRound) and saturating; NaN converts to 0.
func fpToInt(ft uint32, v uint64, mode uint32, unsigned bool, n uint32, fbits uint32) uint64 {
	var x float64
	if ft == ftSingle {
		x = float64(f32(v))
	} else {
		x = f64(v)
	}
	if x != x {
		return 0
	}
	if fbits != 0 {
		x = math.Ldexp(x, int(fbits))
	}
	x = roundMode(x, mode)
	if unsigned {
		if x <= 0 {
			return 0
		}
		max := math.Ldexp(1, int(n))
		if x >= max {
			return ones(n)
		}
		return uint64(x)
	}
	max := math.Ldexp(1, int(n-1))
	if x >= max {
		return ones(n - 1)
	}
	if x < -max {
		return uint64(1) << (n - 1) & ones(n) // the most negative value
	}
	return uint64(int64(x)) & ones(n)
}

// intToFP converts an n-bit integer (fbits of them fractional).
func intToFP(ft uint32, v uint64, unsigned bool, n uint32, fbits uint32) uint64 {
	if ft == ftSingle {
		var f float32
		if unsigned {
			f = float32(v & ones(n))
		} else {
			f = float32(int64(signExtend(v, n)))
		}
		if fbits != 0 {
			f = float32(math.Ldexp(float64(f), -int(fbits)))
		}
		return b32(f)
	}
	var f float64
	if unsigned {
		f = float64(v & ones(n))
	} else {
		f = float64(int64(signExtend(v, n)))
	}
	if fbits != 0 {
		f = math.Ldexp(f, -int(fbits))
	}
	return b64(f)
}

// Half precision conversions (IEEE binary16).

func half2single(h uint64) uint64 {
	sign := uint32(h>>15&1) << 31
	exp := uint32(h >> 10 & 0x1F)
	frac := uint32(h & 0x3FF)
	switch {
	case exp == 0x1F:
		if frac == 0 {
			return uint64(sign | 0x7F800000)
		}
		return uint64(sign | 0x7FC00000 | frac<<13) // quieted
	case exp == 0:
		if frac == 0 {
			return uint64(sign)
		}
		// Subnormal: normalize.
		s := bits.LeadingZeros32(frac) - 21
		frac = frac << uint(s) & 0x3FF
		return uint64(sign | uint32(127-15-s+1)<<23 | frac<<13)
	}
	return uint64(sign | (exp+127-15)<<23 | frac<<13)
}

func half2double(h uint64) uint64 {
	if h>>10&0x1F == 0x1F && h&0x3FF != 0 {
		return uint64(h>>15&1)<<63 | 0x7FF8000000000000 | (h&0x3FF)<<42
	}
	return b64(float64(f32(half2single(h))))
}

// double2half rounds to nearest even.
func double2half(f float64) uint64 {
	b := math.Float64bits(f)
	sign := b >> 63 << 15
	if f != f {
		return sign | 0x7E00 | b>>42&0x1FF
	}
	a := math.Abs(f)
	if a >= 65520 { // rounds to infinity
		return sign | 0x7C00
	}
	if a < math.Ldexp(1, -25) { // rounds to zero (ties to even at 2^-25)
		if a == math.Ldexp(1, -25) {
			return sign
		}
		return sign
	}
	// Scale so that the result's least significant bit is 1.0.
	exp := math.Ilogb(a)
	if exp < -14 {
		exp = -14
	}
	m := math.RoundToEven(math.Ldexp(a, 10-exp))
	if m >= 2048 {
		m /= 2
		exp++
	}
	if exp > 15 {
		return sign | 0x7C00
	}
	mi := uint64(m)
	if mi < 1024 { // subnormal
		return sign | mi
	}
	return sign | uint64(exp+15)<<10 | mi&0x3FF
}

func single2half(v uint64) uint64 {
	if isNaN32(v) {
		return uint64(v>>31&1)<<15 | 0x7E00 | v>>13&0x1FF
	}
	return double2half(float64(f32(v)))
}

// vfpExpandImm expands an 8-bit floating-point immediate.
func vfpExpandImm(imm8 uint32, ft uint32) uint64 {
	sign := uint64(imm8 >> 7)
	b6 := uint64(imm8 >> 6 & 1)
	switch ft {
	case ftSingle:
		exp := (b6^1)<<7 | replicate(b6, 1)&ones(5)<<2 | uint64(imm8>>4&3)
		return sign<<31 | exp<<23 | uint64(imm8&15)<<19
	case ftHalf:
		exp := (b6^1)<<4 | replicate(b6, 1)&ones(2)<<2 | uint64(imm8>>4&3)
		return sign<<15 | exp<<10 | uint64(imm8&15)<<6
	default:
		exp := (b6^1)<<10 | replicate(b6, 1)&ones(8)<<2 | uint64(imm8>>4&3)
		return sign<<63 | exp<<52 | uint64(imm8&15)<<48
	}
}

// fpScalar executes the scalar floating-point group (op0 = x0x1).
func (c *CPU) fpScalar(insn uint32) bool {
	if insn>>29&1 != 0 {
		return c.undefined(insn)
	}
	ft := insn >> 22 & 3
	rd := insn & 31
	rn := insn >> 5 & 31
	rm := insn >> 16 & 31
	if insn>>24&1 != 0 { // 3 source
		if insn>>31 != 0 || (ft != ftSingle && ft != ftDouble) {
			return c.undefined(insn)
		}
		ra := insn >> 10 & 31
		a, n, m := c.V[ra][0], c.V[rn][0], c.V[rm][0]
		// FMADD a+n*m, FMSUB a-n*m, FNMADD -a-n*m, FNMSUB -a+n*m: the
		// operands are negated (as FPNeg, NaNs included), then fused.
		op := insn>>21&1<<1 | insn>>15&1
		if op == 1 || op == 2 {
			n ^= signMask(ft)
		}
		if op >= 2 {
			a ^= signMask(ft)
		}
		res := fpMulAdd(ft, a&fpMask(ft), n&fpMask(ft), m&fpMask(ft))
		c.setV(rd, res)
		c.PC += 4
		return true
	}
	if insn>>21&1 == 0 { // fixed-point conversions
		return c.fpFixed(insn, ft, rd, rn)
	}
	switch {
	case insn>>10&3 == 1: // FCCMP, FCCMPE
		if !c.fpOK(ft) || insn>>31 != 0 {
			return c.undefined(insn)
		}
		if holds(insn>>12&15, c.NZCV) {
			c.NZCV = fpCompare(ft, c.V[rn][0], c.V[rm][0])
		} else {
			c.NZCV = uint64(insn&15) << 28
		}
	case insn>>10&3 == 2: // 2 source
		if !c.fpOK(ft) || insn>>31 != 0 {
			return c.undefined(insn)
		}
		a, b := c.V[rn][0]&fpMask(ft), c.V[rm][0]&fpMask(ft)
		var res uint64
		switch insn >> 12 & 15 {
		case 0:
			res = fpOp(ft, a, b, func(x, y float64) float64 { return x * y }, func(x, y float32) float32 { return x * y })
		case 1:
			res = fpOp(ft, a, b, func(x, y float64) float64 { return x / y }, func(x, y float32) float32 { return x / y })
		case 2:
			res = fpOp(ft, a, b, func(x, y float64) float64 { return x + y }, func(x, y float32) float32 { return x + y })
		case 3:
			res = fpOp(ft, a, b, func(x, y float64) float64 { return x - y }, func(x, y float32) float32 { return x - y })
		case 4:
			res = fpMax(ft, a, b, false)
		case 5:
			res = fpMin(ft, a, b, false)
		case 6:
			res = fpMax(ft, a, b, true)
		case 7:
			res = fpMin(ft, a, b, true)
		case 8:
			res = fpOp(ft, a, b, func(x, y float64) float64 { return -(x * y) }, func(x, y float32) float32 { return -(x * y) })
		default:
			return c.undefined(insn)
		}
		c.setV(rd, res)
	case insn>>10&3 == 3: // FCSEL
		if !c.fpOK(ft) || insn>>31 != 0 {
			return c.undefined(insn)
		}
		if holds(insn>>12&15, c.NZCV) {
			c.setV(rd, c.V[rn][0]&fpMask(ft))
		} else {
			c.setV(rd, c.V[rm][0]&fpMask(ft))
		}
	case insn>>10&7 == 4: // FMOV (immediate)
		if !c.fpOK(ft) || insn>>5&31 != 0 || insn>>31 != 0 {
			return c.undefined(insn)
		}
		c.setV(rd, vfpExpandImm(insn>>13&0xFF, ft))
	case insn>>10&15 == 8: // FCMP, FCMPE
		if !c.fpOK(ft) || insn>>14&3 != 0 || insn&7 != 0 || insn>>31 != 0 {
			return c.undefined(insn)
		}
		b := c.V[rm][0]
		if insn>>3&1 != 0 {
			b = 0
		}
		c.NZCV = fpCompare(ft, c.V[rn][0], b)
	case insn>>10&31 == 16: // 1 source
		return c.fp1(insn, ft, rd, rn)
	case insn>>10&63 == 0: // integer conversions
		return c.fpInt(insn, ft, rd, rn)
	default:
		return c.undefined(insn)
	}
	c.PC += 4
	return true
}

// fpMulAdd is FPMulAdd: a + n*m, fused, with the NaN rules of the
// architecture (the addend's NaN first; inf*0 is invalid even then).
func fpMulAdd(ft uint32, a, n, m uint64) uint64 {
	inf0 := func(x, y uint64) bool {
		return isInf(ft, x) && isZero(ft, y) || isZero(ft, x) && isInf(ft, y)
	}
	switch {
	case isSNaN(ft, a):
		return quiet(ft, a)
	case isSNaN(ft, n):
		return quiet(ft, n)
	case isSNaN(ft, m):
		return quiet(ft, m)
	case isNaN(ft, a):
		if inf0(n, m) {
			return defaultNaN(ft)
		}
		return a
	case isNaN(ft, n):
		return n
	case isNaN(ft, m):
		return m
	}
	if ft == ftSingle {
		return b32(fma32(f32(n), f32(m), f32(a)))
	}
	return b64(math.FMA(f64(n), f64(m), f64(a)))
}

func isInf(ft uint32, v uint64) bool {
	if ft == ftSingle {
		return v&0x7FFFFFFF == 0x7F800000
	}
	return v&^(1<<63) == 0x7FF0000000000000
}

func defaultNaN(ft uint32) uint64 {
	if ft == ftSingle {
		return defaultNaN32
	}
	return defaultNaN64
}

func fma32(x, y, z float32) float32 {
	// A float64 FMA rounded to float32 is a correctly rounded float32 FMA
	// except in rare double-rounding cases; do it exactly instead.
	return float32(math.FMA(float64(x), float64(y), float64(z)))
}

func (c *CPU) fpOK(ft uint32) bool { return ft == ftSingle || ft == ftDouble }

func fpMask(ft uint32) uint64 {
	switch ft {
	case ftSingle:
		return 0xFFFFFFFF
	case ftHalf:
		return 0xFFFF
	}
	return ^uint64(0)
}

func (c *CPU) fp1(insn, ft, rd, rn uint32) bool {
	if insn>>31 != 0 {
		return c.undefined(insn)
	}
	opc := insn >> 15 & 63
	v := c.V[rn][0]
	if opc>>2 == 1 { // FCVT between precisions
		to := opc & 3
		if to == ft || to == 2 || ft == 2 {
			return c.undefined(insn)
		}
		var res uint64
		switch {
		case ft == ftSingle && to == ftDouble:
			if isNaN32(v) {
				res = uint64(v>>31)<<63 | 0x7FF8000000000000 | (v&0x3FFFFF)<<29
			} else {
				res = b64(float64(f32(v)))
			}
		case ft == ftDouble && to == ftSingle:
			if isNaN64(v) {
				res = v>>63<<31 | 0x7FC00000 | v>>29&0x3FFFFF
			} else {
				res = b32(float32(f64(v)))
			}
		case ft == ftHalf && to == ftSingle:
			res = half2single(v & 0xFFFF)
		case ft == ftHalf && to == ftDouble:
			res = half2double(v & 0xFFFF)
		case ft == ftSingle && to == ftHalf:
			res = single2half(v & 0xFFFFFFFF)
		case ft == ftDouble && to == ftHalf:
			if isNaN64(v) {
				res = v>>63<<15 | 0x7E00 | v>>42&0x1FF
			} else {
				res = double2half(f64(v))
			}
		}
		c.setV(rd, res)
		c.PC += 4
		return true
	}
	if !c.fpOK(ft) {
		return c.undefined(insn)
	}
	var res uint64
	switch opc {
	case 0: // FMOV
		res = v & fpMask(ft)
	case 1: // FABS
		res = v & fpMask(ft) &^ signMask(ft)
	case 2: // FNEG
		res = (v ^ signMask(ft)) & fpMask(ft)
	case 3: // FSQRT
		if ft == ftSingle {
			res = b32(float32(math.Sqrt(float64(f32(v)))))
			if isNaN32(v) {
				res = quiet(ft, v&fpMask(ft))
			}
		} else {
			res = b64(math.Sqrt(f64(v)))
			if isNaN64(v) {
				res = quiet(ft, v)
			}
		}
	case 8, 9, 10, 11, 12: // FRINTN, P, M, Z, A
		res = fpRound(ft, v&fpMask(ft), opc-8)
	case 14, 15: // FRINTX, FRINTI: the current mode (to nearest)
		res = fpRound(ft, v&fpMask(ft), 0)
	default:
		return c.undefined(insn)
	}
	c.setV(rd, res)
	c.PC += 4
	return true
}

func signMask(ft uint32) uint64 {
	switch ft {
	case ftSingle:
		return 1 << 31
	case ftHalf:
		return 1 << 15
	}
	return 1 << 63
}

// Conversions between floating point and integers, and FMOV to and from
// general registers.
func (c *CPU) fpInt(insn, ft, rd, rn uint32) bool {
	sf := insn>>31 != 0
	rmode := insn >> 19 & 3
	opc := insn >> 16 & 7
	n := uint32(32)
	if sf {
		n = 64
	}
	if ft == ftHalf {
		return c.undefined(insn) // FEAT_FP16
	}
	switch {
	case opc == 6 || opc == 7: // FMOV
		switch {
		case rmode == 0 && (ft == ftSingle && !sf || ft == ftDouble && sf):
			if opc == 6 {
				c.setR(rd, c.V[rn][0]&fpMask(ft), sf)
			} else {
				c.setV(rd, c.x(rn)&fpMask(ft))
			}
		case rmode == 1 && ft == 2 && sf: // the top half of a vector
			if opc == 6 {
				c.setX(rd, c.V[rn][1])
			} else {
				c.V[rd][1] = c.x(rn)
			}
		default:
			return c.undefined(insn)
		}
	case opc == 2 || opc == 3: // SCVTF, UCVTF
		if rmode != 0 || ft == 2 {
			return c.undefined(insn)
		}
		c.setV(rd, intToFP(ft, c.x(rn), opc == 3, n, 0))
	case opc == 0 || opc == 1 || opc == 4 || opc == 5: // FCVT[NPMZA][SU]
		if ft == 2 || (opc >= 4 && rmode != 0) {
			return c.undefined(insn)
		}
		mode := rmode // N, P, M, Z
		if opc >= 4 {
			mode = 4 // A
		}
		c.setR(rd, fpToInt(ft, c.V[rn][0]&fpMask(ft), mode, opc&1 != 0, n, 0), sf)
	default:
		return c.undefined(insn)
	}
	c.PC += 4
	return true
}

// Conversions between floating point and fixed point.
func (c *CPU) fpFixed(insn, ft, rd, rn uint32) bool {
	sf := insn>>31 != 0
	rmode := insn >> 19 & 3
	opc := insn >> 16 & 7
	scale := insn >> 10 & 63
	if ft == 2 || ft == ftHalf || (!sf && scale < 32) {
		return c.undefined(insn)
	}
	n := uint32(32)
	if sf {
		n = 64
	}
	fbits := 64 - scale
	switch {
	case rmode == 0 && (opc == 2 || opc == 3):
		c.setV(rd, intToFP(ft, c.x(rn), opc == 3, n, fbits))
	case rmode == 3 && (opc == 0 || opc == 1):
		c.setR(rd, fpToInt(ft, c.V[rn][0]&fpMask(ft), 3, opc == 1, n, fbits), sf)
	default:
		return c.undefined(insn)
	}
	c.PC += 4
	return true
}
