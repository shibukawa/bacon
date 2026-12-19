package a64

import (
	"math"
)

// Half precision (FEAT_FP16) arithmetic, and the conversions between half
// and single or double precision. Unlike the single and double precision
// code, this follows FPCR (RMode, FZ16, DN, AHP for the conversions, FZ
// for the single-precision operands of FMLAL) and sets the cumulative
// exception flags of FPSR, as the architecture's pseudocode does.
//
// Half-precision values are exact in a float64, and so are the sums and
// products of two of them. An inexact intermediate result (a quotient, a
// square root, a fused sum) is rounded to odd in float64 before it is
// rounded to the destination format, which gives the correctly rounded
// result in every rounding mode: a float64 has more than twice the bits.

const (
	fpcrAHP  = 1 << 26
	fpcrDN   = 1 << 25
	fpcrFZ   = 1 << 24
	fpcrFZ16 = 1 << 19

	fpsrIOC = 1 << 0
	fpsrDZC = 1 << 1
	fpsrOFC = 1 << 2
	fpsrUFC = 1 << 3
	fpsrIXC = 1 << 4
	fpsrIDC = 1 << 7
)

// Rounding modes of FPCR.RMode (and of roundMode, which adds 4, ties away).
const (
	rnTiesEven = 0
	rnPlusInf  = 1
	rnMinusInf = 2
	rnZero     = 3
	rnTiesAway = 4
)

func (c *CPU) rmode() uint32 { return uint32(c.FPCR>>22) & 3 }

// fpFmt is a binary interchange format with ebits of exponent and mbits
// of fraction.
type fpFmt struct{ ebits, mbits uint }

var (
	fmtHalf   = fpFmt{5, 10}
	fmtSingle = fpFmt{8, 23}
)

func (f fpFmt) signBit() uint64 { return 1 << (f.ebits + f.mbits) }
func (f fpFmt) inf(neg bool) uint64 {
	return b2u64(neg)*f.signBit() | (1<<f.ebits-1)<<f.mbits
}
func (f fpFmt) zero(neg bool) uint64 { return b2u64(neg) * f.signBit() }
func (f fpFmt) defaultNaN() uint64   { return f.inf(false) | 1<<(f.mbits-1) }
func (f fpFmt) maxNormal(neg bool) uint64 {
	return b2u64(neg)*f.signBit() | (1<<f.ebits-2)<<f.mbits | (1<<f.mbits - 1)
}

// fz is whether f flushes subnormals (FZ16 for half, FZ otherwise).
func (c *CPU) fz(f fpFmt) bool {
	if f == fmtHalf {
		return c.FPCR&fpcrFZ16 != 0
	}
	return c.FPCR&fpcrFZ != 0
}

// round is FPRoundBase: x, exact (or rounded to odd), to format f in the
// current rounding mode, with flush to zero if fz. ahp is the alternative
// half-precision format, which has no infinities and saturates.
func (c *CPU) round(x float64, f fpFmt, fz, ahp bool) uint64 {
	neg := math.Signbit(x)
	a := math.Abs(x)
	if a == 0 {
		return f.zero(neg)
	}
	bias := 1<<(f.ebits-1) - 1
	minExp := 1 - bias
	exp := math.Ilogb(a)
	if exp < minExp && fz {
		c.FPSR |= fpsrUFC
		return f.zero(neg)
	}
	e := max(exp, minExp)
	m := math.Ldexp(a, int(f.mbits)-e)
	ip := math.Floor(m)
	frac := m - ip
	mi := uint64(ip)
	mode := c.rmode()
	var up bool
	switch mode {
	case rnTiesEven:
		up = frac > 0.5 || frac == 0.5 && mi&1 != 0
	case rnPlusInf:
		up = frac != 0 && !neg
	case rnMinusInf:
		up = frac != 0 && neg
	}
	if exp < minExp && frac != 0 {
		c.FPSR |= fpsrUFC
	}
	if up {
		mi++
		if mi == 1<<(f.mbits+1) {
			mi >>= 1
			e++
		}
	}
	var biased uint64
	if mi >= 1<<f.mbits {
		biased = uint64(e + bias)
		mi -= 1 << f.mbits
	}
	if ahp {
		if biased >= 1<<f.ebits {
			c.FPSR |= fpsrIOC
			return b2u64(neg)*f.signBit() | (f.signBit() - 1)
		}
	} else if biased >= 1<<f.ebits-1 {
		c.FPSR |= fpsrOFC | fpsrIXC
		if mode == rnTiesEven || mode == rnPlusInf && !neg || mode == rnMinusInf && neg {
			return f.inf(neg)
		}
		return f.maxNormal(neg)
	}
	if frac != 0 {
		c.FPSR |= fpsrIXC
	}
	return b2u64(neg)*f.signBit() | biased<<f.mbits | mi
}

// rto rounds x + lo (lo the error of x, much smaller) to odd: to the one
// of the two floats around it whose last bit is set, if inexact.
func rto(x, lo float64) float64 {
	if lo == 0 || x == 0 {
		return x
	}
	b := math.Float64bits(x)
	if (lo < 0) != (x < 0) { // the exact value is nearer to zero
		b--
	}
	return math.Float64frombits(b | 1)
}

// twoSum returns a+b and its rounding error.
func twoSum(a, b float64) (s, e float64) {
	s = a + b
	bb := s - a
	e = (a - (s - bb)) + (b - bb)
	return s, e
}

// zeroResult is the zero an exact zero sum or difference gives: -0 when
// rounding towards minus infinity.
func (c *CPU) zeroResult(f fpFmt) uint64 { return f.zero(c.rmode() == rnMinusInf) }

// Half-precision operands.

func hIsNaN(h uint64) bool  { return h&0x7C00 == 0x7C00 && h&0x3FF != 0 }
func hIsSNaN(h uint64) bool { return hIsNaN(h) && h&0x200 == 0 }
func hIsQNaN(h uint64) bool { return hIsNaN(h) && h&0x200 != 0 }

// halfValue is the value of h (not a NaN); ahp reads it in the
// alternative format, without infinities.
func halfValue(h uint64, ahp bool) float64 {
	e := int(h >> 10 & 31)
	f := float64(h & 0x3FF)
	var v float64
	switch {
	case e == 31 && !ahp:
		v = math.Inf(1)
	case e == 0:
		v = math.Ldexp(f, -24)
	default:
		v = math.Ldexp(1024+f, e-25)
	}
	if h&0x8000 != 0 {
		v = -v
	}
	return v
}

// hval is FPUnpack of a half-precision operand (not a NaN): subnormals are
// zero with FZ16 (which, unlike FZ, raises no exception).
func (c *CPU) hval(h uint64) float64 {
	if h&0x7C00 == 0 && c.FPCR&fpcrFZ16 != 0 {
		return fmtZero(h&0x8000 != 0)
	}
	return halfValue(h, false)
}

// fmtZero is a signed zero.
func fmtZero(neg bool) float64 {
	if neg {
		return math.Copysign(0, -1)
	}
	return 0
}

func (c *CPU) hround(x float64) uint64 { return c.round(x, fmtHalf, c.fz(fmtHalf), false) }

// hNaN is FPProcessNaN for half precision.
func (c *CPU) hNaN(h uint64) uint64 {
	if h&0x200 == 0 {
		c.FPSR |= fpsrIOC
	}
	if c.FPCR&fpcrDN != 0 {
		return defaultNaN16
	}
	return h | 0x200
}

// hNaNs is FPProcessNaNs: the NaN result, if a or b is a NaN.
func (c *CPU) hNaNs(a, b uint64) (uint64, bool) {
	switch {
	case hIsSNaN(a):
		return c.hNaN(a), true
	case hIsSNaN(b):
		return c.hNaN(b), true
	case hIsNaN(a):
		return c.hNaN(a), true
	case hIsNaN(b):
		return c.hNaN(b), true
	}
	return 0, false
}

func (c *CPU) hNaNs3(a, b, d uint64) (uint64, bool) {
	switch {
	case hIsSNaN(a):
		return c.hNaN(a), true
	case hIsSNaN(b):
		return c.hNaN(b), true
	case hIsSNaN(d):
		return c.hNaN(d), true
	}
	if !hIsNaN(b) {
		b = d // then the quiet NaNs in order a, b, d
	}
	return c.hNaNs(a, b)
}

// invalid raises Invalid Operation and returns the default NaN of f.
func (c *CPU) invalid(f fpFmt) uint64 {
	c.FPSR |= fpsrIOC
	return f.defaultNaN()
}

// Operations on unpacked operands (no NaNs), rounded to f.

func (c *CPU) addVal(x, y float64, f fpFmt) uint64 {
	xi, yi := math.IsInf(x, 0), math.IsInf(y, 0)
	switch {
	case xi && yi && math.Signbit(x) != math.Signbit(y):
		return c.invalid(f)
	case xi:
		return f.inf(math.Signbit(x))
	case yi:
		return f.inf(math.Signbit(y))
	case x == 0 && y == 0 && math.Signbit(x) == math.Signbit(y):
		return f.zero(math.Signbit(x))
	}
	s, e := twoSum(x, y)
	if s == 0 {
		return c.zeroResult(f)
	}
	return c.round(rto(s, e), f, c.fz(f), false)
}

func (c *CPU) mulVal(x, y float64, f fpFmt, mulx bool) uint64 {
	neg := math.Signbit(x) != math.Signbit(y)
	xi, yi := math.IsInf(x, 0), math.IsInf(y, 0)
	switch {
	case xi && y == 0 || x == 0 && yi:
		if mulx {
			return f.zero(neg) | 1<<(f.ebits+f.mbits-1) // 2.0
		}
		return c.invalid(f)
	case xi || yi:
		return f.inf(neg)
	case x == 0 || y == 0:
		return f.zero(neg)
	}
	return c.round(x*y, f, c.fz(f), false) // exact for halves
}

func (c *CPU) divVal(x, y float64, f fpFmt) uint64 {
	neg := math.Signbit(x) != math.Signbit(y)
	xi, yi := math.IsInf(x, 0), math.IsInf(y, 0)
	switch {
	case xi && yi || x == 0 && y == 0:
		return c.invalid(f)
	case xi || y == 0:
		if !xi {
			c.FPSR |= fpsrDZC
		}
		return f.inf(neg)
	case x == 0 || yi:
		return f.zero(neg)
	}
	q := x / y
	r := math.FMA(-q, y, x) // exact: x = q*y + r
	if y < 0 {
		r = -r
	}
	return c.round(rto(q, r), f, c.fz(f), false)
}

// mulAddVal is FPMulAdd on operands that are not NaNs: a + n*m, fused.
func (c *CPU) mulAddVal(a, n, m float64, f fpFmt) uint64 {
	signP := math.Signbit(n) != math.Signbit(m)
	infP := math.IsInf(n, 0) || math.IsInf(m, 0)
	zeroP := n == 0 || m == 0
	infA := math.IsInf(a, 0)
	signA := math.Signbit(a)
	switch {
	case math.IsInf(n, 0) && m == 0 || n == 0 && math.IsInf(m, 0) || infA && infP && signA != signP:
		return c.invalid(f)
	case infA && !signA || infP && !signP:
		return f.inf(false)
	case infA || infP:
		return f.inf(true)
	case a == 0 && zeroP && signA == signP:
		return f.zero(signA)
	}
	s, e := twoSum(a, n*m) // the product of halves is exact
	if s == 0 {
		return c.zeroResult(f)
	}
	return c.round(rto(s, e), f, c.fz(f), false)
}

// stepVal is FRECPS (k = 2: 2 - n*m) and FRSQRTS (k = 3: (3 - n*m) / 2),
// with n already negated.
func (c *CPU) stepVal(n, m float64, k float64, f fpFmt) uint64 {
	ni, mi := math.IsInf(n, 0), math.IsInf(m, 0)
	switch {
	case ni && m == 0 || n == 0 && mi:
		if k == 2 {
			return f.zero(false) | 1<<(f.ebits+f.mbits-1) // 2.0
		}
		return f.zero(false) | (1<<(f.ebits-1)-1)<<f.mbits | 1<<(f.mbits-1) // 1.5
	case ni || mi:
		return f.inf(math.Signbit(n) != math.Signbit(m))
	}
	s, e := twoSum(k, n*m)
	if k == 3 {
		s, e = s/2, e/2
	}
	if s == 0 {
		return c.zeroResult(f)
	}
	return c.round(rto(s, e), f, c.fz(f), false)
}

// Half-precision operations on encodings.

func (c *CPU) hAdd(a, b uint64, sub bool) uint64 {
	if r, ok := c.hNaNs(a, b); ok {
		return r
	}
	y := c.hval(b)
	if sub {
		y = -y
	}
	return c.addVal(c.hval(a), y, fmtHalf)
}

func (c *CPU) hMul(a, b uint64, mulx bool) uint64 {
	if r, ok := c.hNaNs(a, b); ok {
		return r
	}
	return c.mulVal(c.hval(a), c.hval(b), fmtHalf, mulx)
}

func (c *CPU) hDiv(a, b uint64) uint64 {
	if r, ok := c.hNaNs(a, b); ok {
		return r
	}
	return c.divVal(c.hval(a), c.hval(b), fmtHalf)
}

// hMulAdd is a + n*m, fused (FMLA, FMADD).
func (c *CPU) hMulAdd(a, n, m uint64) uint64 {
	r, done := c.hNaNs3(a, n, m)
	if hIsQNaN(a) && !hIsNaN(n) && !hIsNaN(m) {
		x, y := c.hval(n), c.hval(m)
		if math.IsInf(x, 0) && y == 0 || x == 0 && math.IsInf(y, 0) {
			return c.invalid(fmtHalf)
		}
	}
	if done {
		return r
	}
	return c.mulAddVal(c.hval(a), c.hval(n), c.hval(m), fmtHalf)
}

func (c *CPU) hStep(a, b uint64, k float64) uint64 {
	a ^= 0x8000
	if r, ok := c.hNaNs(a, b); ok {
		return r
	}
	return c.stepVal(c.hval(a), c.hval(b), k, fmtHalf)
}

func (c *CPU) hSqrt(a uint64) uint64 {
	if hIsNaN(a) {
		return c.hNaN(a)
	}
	x := c.hval(a)
	switch {
	case x == 0:
		return fmtHalf.zero(math.Signbit(x))
	case x < 0:
		return c.invalid(fmtHalf)
	case math.IsInf(x, 1):
		return fmtHalf.inf(false)
	}
	s := math.Sqrt(x)
	return c.hround(rto(s, math.FMA(-s, s, x)))
}

// hMaxMin is FMAX, FMIN, FMAXNM, FMINNM.
func (c *CPU) hMaxMin(a, b uint64, isMax, num bool) uint64 {
	if num {
		// A quiet NaN loses against anything else.
		inf := uint64(0x7C00)
		if isMax {
			inf = 0xFC00
		}
		if hIsQNaN(a) && !hIsQNaN(b) {
			a = inf
		} else if hIsQNaN(b) && !hIsQNaN(a) {
			b = inf
		}
	}
	if r, ok := c.hNaNs(a, b); ok {
		return r
	}
	x, y := c.hval(a), c.hval(b)
	if x == 0 && y == 0 {
		if isMax {
			return fmtHalf.zero(math.Signbit(x) && math.Signbit(y))
		}
		return fmtHalf.zero(math.Signbit(x) || math.Signbit(y))
	}
	v := y
	if isMax == (x > y) {
		v = x
	}
	if math.IsInf(v, 0) {
		return fmtHalf.inf(v < 0)
	}
	return c.hround(v)
}

// hCompare is FPCompare: 0 less, 1 equal, 2 greater, 3 unordered.
// Unordered raises Invalid Operation if signal, or for a signaling NaN.
func (c *CPU) hCompare(a, b uint64, signal bool) int {
	if hIsNaN(a) || hIsNaN(b) {
		if signal || hIsSNaN(a) || hIsSNaN(b) {
			c.FPSR |= fpsrIOC
		}
		return 3
	}
	x, y := c.hval(a), c.hval(b)
	switch {
	case x == y:
		return 1
	case x < y:
		return 0
	}
	return 2
}

// cmpNZCV is the NZCV of FCMP for a relation of hCompare.
var cmpNZCV = [4]uint64{0x8 << 28, 0x6 << 28, 0x2 << 28, 0x3 << 28}

// hRoundInt is FRINT* in mode (as roundMode); exact raises Inexact.
func (c *CPU) hRoundInt(a uint64, mode uint32, exact bool) uint64 {
	if hIsNaN(a) {
		return c.hNaN(a)
	}
	x := c.hval(a)
	switch {
	case math.IsInf(x, 0):
		return fmtHalf.inf(x < 0)
	case x == 0:
		return fmtHalf.zero(math.Signbit(x))
	}
	r := roundMode(x, mode)
	if exact && r != x {
		c.FPSR |= fpsrIXC
	}
	if r == 0 {
		return fmtHalf.zero(math.Signbit(x))
	}
	return c.hround(r)
}

// hToInt is FPToFixed: to an n-bit integer with fbits fraction bits.
func (c *CPU) hToInt(a uint64, mode uint32, unsigned bool, n, fbits uint32) uint64 {
	if hIsNaN(a) {
		c.FPSR |= fpsrIOC
		return 0
	}
	return c.toInt(math.Ldexp(c.hval(a), int(fbits)), mode, unsigned, n)
}

// toInt converts x (not a NaN) to an n-bit integer, saturating.
func (c *CPU) toInt(x float64, mode uint32, unsigned bool, n uint32) uint64 {
	r := roundMode(x, mode)
	if unsigned {
		switch {
		case r < 0:
			c.FPSR |= fpsrIOC
			return 0
		case r >= math.Ldexp(1, int(n)):
			c.FPSR |= fpsrIOC
			return ones(n)
		}
		if r != x {
			c.FPSR |= fpsrIXC
		}
		return uint64(r)
	}
	lim := math.Ldexp(1, int(n-1))
	switch {
	case r >= lim:
		c.FPSR |= fpsrIOC
		return ones(n - 1)
	case r < -lim:
		c.FPSR |= fpsrIOC
		return uint64(1) << (n - 1)
	}
	if r != x {
		c.FPSR |= fpsrIXC
	}
	return uint64(int64(r)) & ones(n)
}

// intVal is the value of an n-bit integer as a float64 rounded to odd.
func intVal(v uint64, unsigned bool, n uint32) float64 {
	if unsigned {
		u := v & ones(n)
		x := float64(u)
		switch {
		case x >= 0x1p64 || uint64(x) > u:
			return rto(x, -1)
		case uint64(x) < u:
			return rto(x, 1)
		}
		return x
	}
	s := int64(signExtend(v, n))
	x := float64(s)
	switch {
	case x >= 0x1p63 || int64(x) > s:
		return rto(x, -1)
	case int64(x) < s:
		return rto(x, 1)
	}
	return x
}

// intToHalf is FixedToFP to half precision.
func (c *CPU) intToHalf(v uint64, unsigned bool, n, fbits uint32) uint64 {
	x := intVal(v, unsigned, n)
	if x == 0 {
		return 0
	}
	return c.hround(math.Ldexp(x, -int(fbits)))
}

// hRecipEstimate is FRECPE for half precision.
func (c *CPU) hRecipEstimate(a uint64) uint64 {
	if hIsNaN(a) {
		return c.hNaN(a)
	}
	x := c.hval(a)
	neg := math.Signbit(x)
	switch {
	case math.IsInf(x, 0):
		return fmtHalf.zero(neg)
	case x == 0:
		c.FPSR |= fpsrDZC
		return fmtHalf.inf(neg)
	case math.Abs(x) < 0x1p-16:
		c.FPSR |= fpsrOFC | fpsrIXC
		mode := c.rmode()
		if mode == rnTiesEven || mode == rnPlusInf && !neg || mode == rnMinusInf && neg {
			return fmtHalf.inf(neg)
		}
		return fmtHalf.maxNormal(neg)
	case c.fz(fmtHalf) && math.Abs(x) >= 0x1p14:
		c.FPSR |= fpsrUFC
		return fmtHalf.zero(neg)
	}
	frac := (a & 0x3FF) << 42
	exp := int64(a >> 10 & 31)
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
	return a&0x8000 | uint64(rexp&31)<<10 | frac>>42
}

// hRSqrtEstimate is FRSQRTE for half precision.
func (c *CPU) hRSqrtEstimate(a uint64) uint64 {
	if hIsNaN(a) {
		return c.hNaN(a)
	}
	x := c.hval(a)
	switch {
	case x == 0:
		c.FPSR |= fpsrDZC
		return fmtHalf.inf(math.Signbit(x))
	case x < 0:
		return c.invalid(fmtHalf)
	case math.IsInf(x, 1):
		return 0
	}
	frac := (a & 0x3FF) << 42
	exp := int64(a >> 10 & 31)
	if exp == 0 {
		for frac>>51&1 == 0 {
			frac = frac << 1 & (1<<52 - 1)
			exp--
		}
		frac = frac << 1 & (1<<52 - 1)
	}
	var scaled uint64
	if exp&1 == 0 {
		scaled = 1<<8 | frac>>44
	} else {
		scaled = 1<<7 | frac>>45
	}
	rexp := floorDiv(44-exp, 2)
	return uint64(rexp&31)<<10 | (recipSqrtEstimate(scaled)&0xFF)<<2
}

// hRecpX is FRECPX for half precision.
func (c *CPU) hRecpX(a uint64) uint64 {
	if hIsNaN(a) {
		return c.hNaN(a)
	}
	exp := a >> 10 & 31
	if exp == 0 {
		return a&0x8000 | 0x1E<<10
	}
	return a&0x8000 | (^exp&31)<<10
}

// Conversions between half and single or double precision (FCVT, FCVTL,
// FCVTN), which follow FPCR.AHP but not FZ16.

// cvtFromHalf converts h to single (or double).
func (c *CPU) cvtFromHalf(h uint64, double bool) uint64 {
	ahp := c.FPCR&fpcrAHP != 0
	if !ahp && hIsNaN(h) {
		if hIsSNaN(h) {
			c.FPSR |= fpsrIOC
		}
		sign := h >> 15
		switch {
		case c.FPCR&fpcrDN != 0 && double:
			return defaultNaN64
		case c.FPCR&fpcrDN != 0:
			return defaultNaN32
		case double:
			return sign<<63 | 0x7FF8000000000000 | (h&0x1FF)<<42
		}
		return sign<<31 | 0x7FC00000 | (h&0x1FF)<<13
	}
	x := halfValue(h, ahp)
	if double {
		return b64(x)
	}
	return b32(float32(x))
}

// cvtToHalf converts a single (or double) to half precision.
func (c *CPU) cvtToHalf(v uint64, double bool) uint64 {
	var x float64
	var nan, snan, neg bool
	var payload uint64
	if double {
		nan, snan, neg = isNaN64(v), isSNaN64(v), v>>63 != 0
		payload = v >> 42 & 0x1FF
		x = f64(v)
		if v>>52&0x7FF == 0 && v<<12 != 0 && c.FPCR&fpcrFZ != 0 {
			c.FPSR |= fpsrIDC
			x = math.Copysign(0, x)
		}
	} else {
		v &= 0xFFFFFFFF
		nan, snan, neg = isNaN32(v), isSNaN32(v), v>>31 != 0
		payload = v >> 13 & 0x1FF
		x = float64(f32(v))
		if v>>23&0xFF == 0 && v&0x7FFFFF != 0 && c.FPCR&fpcrFZ != 0 {
			c.FPSR |= fpsrIDC
			x = math.Copysign(0, x)
		}
	}
	ahp := c.FPCR&fpcrAHP != 0
	sign := b2u64(neg) << 15
	switch {
	case nan:
		if snan || ahp {
			c.FPSR |= fpsrIOC
		}
		switch {
		case ahp:
			return sign
		case c.FPCR&fpcrDN != 0:
			return defaultNaN16
		}
		return sign | 0x7E00 | payload
	case math.IsInf(x, 0):
		if ahp {
			c.FPSR |= fpsrIOC
			return sign | 0x7FFF
		}
		return sign | 0x7C00
	}
	return c.round(x, fmtHalf, false, ahp)
}
