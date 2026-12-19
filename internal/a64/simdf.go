package a64

import "math"

// Advanced SIMD floating point, single and double precision (half
// precision is in fp16dec.go).

func fpAdd(ft uint32, a, b uint64) uint64 {
	return fpOp(ft, a, b, func(x, y float64) float64 { return x + y }, func(x, y float32) float32 { return x + y })
}

func fpSub(ft uint32, a, b uint64) uint64 {
	return fpOp(ft, a, b, func(x, y float64) float64 { return x - y }, func(x, y float32) float32 { return x - y })
}

func fpMul(ft uint32, a, b uint64) uint64 {
	return fpOp(ft, a, b, func(x, y float64) float64 { return x * y }, func(x, y float32) float32 { return x * y })
}

func fpDiv(ft uint32, a, b uint64) uint64 {
	return fpOp(ft, a, b, func(x, y float64) float64 { return x / y }, func(x, y float32) float32 { return x / y })
}

func fpOne(ft uint32, sign bool, v float64) uint64 {
	if sign {
		v = -v
	}
	if ft == ftSingle {
		return b32(float32(v))
	}
	return b64(v)
}

func infTimesZero(ft uint32, a, b uint64) bool {
	return isInf(ft, a) && isZero(ft, b) || isZero(ft, a) && isInf(ft, b)
}

// fpMulX is FMULX: inf * 0 is 2.0.
func fpMulX(ft uint32, a, b uint64) uint64 {
	if r, ok := nanResult(ft, a, b); ok {
		return r
	}
	if infTimesZero(ft, a, b) {
		return fpOne(ft, signBit(ft, a) != signBit(ft, b), 2)
	}
	return fpMul(ft, a, b)
}

// fpRecipStep is FRECPS: 2 - a*b, fused.
func fpRecipStep(ft uint32, a, b uint64) uint64 {
	a ^= signMask(ft)
	if r, ok := nanResult(ft, a, b); ok {
		return r
	}
	if infTimesZero(ft, a, b) {
		return fpOne(ft, false, 2)
	}
	return fpMulAdd(ft, fpOne(ft, false, 2), a, b)
}

// fpRSqrtStep is FRSQRTS: (3 - a*b) / 2, fused.
func fpRSqrtStep(ft uint32, a, b uint64) uint64 {
	a ^= signMask(ft)
	if r, ok := nanResult(ft, a, b); ok {
		return r
	}
	if infTimesZero(ft, a, b) {
		return fpOne(ft, false, 1.5)
	}
	if ft == ftSingle {
		// Exact in double, then one rounding.
		x := math.FMA(float64(f32(a)), float64(f32(b)), 3) / 2
		return b32(float32(x))
	}
	// One rounding of (3 + a*b)/2: halve a first (exact unless a is
	// tiny, when the sum cannot overflow and halving it is exact).
	x, y := f64(a), f64(b)
	if math.Abs(x) >= 0x1p-1000 {
		return b64(math.FMA(x/2, y, 1.5))
	}
	return b64(math.FMA(x, y, 3) / 2)
}

func fpCmp(ft uint32, a, b uint64, op int) bool {
	if isNaN(ft, a) || isNaN(ft, b) {
		return false
	}
	var x, y float64
	if ft == ftSingle {
		x, y = float64(f32(a)), float64(f32(b))
	} else {
		x, y = f64(a), f64(b)
	}
	switch op {
	case 0:
		return x == y
	case 1:
		return x >= y
	case 2:
		return x > y
	case 3:
		return x <= y
	default:
		return x < y
	}
}

func (c *CPU) threeSameFP(insn uint32, scalar bool) bool {
	q := insn>>30&1 != 0
	u := insn>>29&1 != 0
	a2 := insn>>23&1 != 0
	ft := insn >> 22 & 1
	rm := insn >> 16 & 31
	opcode := insn >> 11 & 31
	rn := insn >> 5 & 31
	rd := insn & 31
	if !scalar && ft == 0 && (!u && opcode == 0x1D || u && opcode == 0x19) {
		return c.fmlal(insn, a2, u, -1)
	}
	esize := uint32(32) << ft
	n := 64 / int(esize)
	if q {
		n *= 2
	}
	if scalar {
		n = 1
		ok := false
		switch opcode {
		case 0x1B: // FMULX
			ok = !u && !a2
		case 0x1C: // FCMEQ, FCMGE, FCMGT
			ok = !(!u && a2)
		case 0x1D: // FACGE, FACGT
			ok = u
		case 0x1F: // FRECPS, FRSQRTS
			ok = !u
		case 0x1A: // FABD
			ok = u && a2
		}
		if !ok {
			return c.undefined(insn)
		}
	} else if ft == ftDouble && !q {
		return c.undefined(insn)
	}
	a := c.get(rn, esize, n)
	b := c.get(rm, esize, n)
	d := c.get(rd, esize, n)
	m := ones(esize)
	mask := func(t bool) uint64 {
		if t {
			return m
		}
		return 0
	}
	var r lanes
	pairwise := u && (opcode == 0x18 || opcode == 0x1E || opcode == 0x1A && !a2)
	if pairwise {
		var cat [32]uint64
		copy(cat[:n], a[:n])
		copy(cat[n:], b[:n])
		for i := 0; i < n; i++ {
			x, y := cat[2*i], cat[2*i+1]
			switch opcode {
			case 0x18:
				if a2 {
					r[i] = fpMin(ft, x, y, true)
				} else {
					r[i] = fpMax(ft, x, y, true)
				}
			case 0x1A:
				r[i] = fpAdd(ft, x, y)
			case 0x1E:
				if a2 {
					r[i] = fpMin(ft, x, y, false)
				} else {
					r[i] = fpMax(ft, x, y, false)
				}
			}
		}
		c.put(rd, esize, n, &r)
		c.PC += 4
		return true
	}
	for i := 0; i < n; i++ {
		x, y := a[i], b[i]
		switch {
		case opcode == 0x18 && !u:
			if a2 {
				r[i] = fpMin(ft, x, y, true)
			} else {
				r[i] = fpMax(ft, x, y, true)
			}
		case opcode == 0x19 && !u: // FMLA, FMLS
			if a2 {
				x ^= signMask(ft)
			}
			r[i] = fpMulAdd(ft, d[i], x, y)
		case opcode == 0x1A && !u:
			if a2 {
				r[i] = fpSub(ft, x, y)
			} else {
				r[i] = fpAdd(ft, x, y)
			}
		case opcode == 0x1A && u && a2: // FABD
			r[i] = fpSub(ft, x, y) &^ signMask(ft)
		case opcode == 0x1B && !a2:
			if u {
				r[i] = fpMul(ft, x, y)
			} else {
				r[i] = fpMulX(ft, x, y)
			}
		case opcode == 0x1C && !u && !a2:
			r[i] = mask(fpCmp(ft, x, y, 0))
		case opcode == 0x1C && u:
			if a2 {
				r[i] = mask(fpCmp(ft, x, y, 2))
			} else {
				r[i] = mask(fpCmp(ft, x, y, 1))
			}
		case opcode == 0x1D && u: // FACGE, FACGT
			ax, ay := x&^signMask(ft), y&^signMask(ft)
			if a2 {
				r[i] = mask(fpCmp(ft, ax, ay, 2))
			} else {
				r[i] = mask(fpCmp(ft, ax, ay, 1))
			}
		case opcode == 0x1E && !u:
			if a2 {
				r[i] = fpMin(ft, x, y, false)
			} else {
				r[i] = fpMax(ft, x, y, false)
			}
		case opcode == 0x1F && !u:
			if a2 {
				r[i] = fpRSqrtStep(ft, x, y)
			} else {
				r[i] = fpRecipStep(ft, x, y)
			}
		case opcode == 0x1F && u && !a2:
			r[i] = fpDiv(ft, x, y)
		default:
			return c.undefined(insn)
		}
	}
	c.put(rd, esize, n, &r)
	c.PC += 4
	return true
}

// recipEstimate and recipSqrtEstimate are the architecture's estimate
// tables, computed.
func recipEstimate(a uint64) uint64 {
	a = a*2 + 1
	b := (uint64(1) << 19) / a
	return (b + 1) / 2
}

func recipSqrtEstimate(a uint64) uint64 {
	if a < 256 {
		a = a*2 + 1
	} else {
		a = a >> 1 << 1
		a = (a + 1) * 2
	}
	b := uint64(512)
	for a*(b+1)*(b+1) < 1<<28 {
		b++
	}
	return (b + 1) / 2
}

// fracExp splits a value into a 52-bit fraction and its exponent.
func fracExp(ft uint32, v uint64) (frac uint64, exp int64) {
	if ft == ftSingle {
		return (v & 0x7FFFFF) << 29, int64(v >> 23 & 0xFF)
	}
	return v & 0xFFFFFFFFFFFFF, int64(v >> 52 & 0x7FF)
}

// fpRecipEstimate is FRECPE.
func fpRecipEstimate(ft uint32, v uint64) uint64 {
	sign := signBit(ft, v)
	switch {
	case isNaN(ft, v):
		if isSNaN(ft, v) {
			return quiet(ft, v)
		}
		return v
	case isInf(ft, v):
		return b2u64(sign) * signMask(ft)
	case isZero(ft, v):
		return infinity(ft, sign)
	}
	abs := v &^ signMask(ft)
	if ft == ftSingle && abs < 0x00200000 || ft == ftDouble && abs < 0x0004000000000000 {
		// Too small: the reciprocal overflows.
		return infinity(ft, sign)
	}
	frac, exp := fracExp(ft, v)
	if exp == 0 {
		if frac>>51&1 == 0 {
			exp = -1
			frac = frac << 2 & (1<<52 - 1)
		} else {
			frac = frac << 1 & (1<<52 - 1)
		}
	}
	scaled := 1<<8 | frac>>44
	var rexp int64
	if ft == ftSingle {
		rexp = 253 - exp
	} else {
		rexp = 2045 - exp
	}
	est := recipEstimate(scaled)
	frac = (est & 0xFF) << 44
	if rexp == 0 {
		frac = 1<<51 | frac>>1
	} else if rexp == -1 {
		frac = 1<<50 | frac>>2
		rexp = 0
	}
	if ft == ftSingle {
		return b2u64(sign)<<31 | uint64(rexp&0xFF)<<23 | frac>>29
	}
	return b2u64(sign)<<63 | uint64(rexp&0x7FF)<<52 | frac
}

// fpRSqrtEstimate is FRSQRTE.
func fpRSqrtEstimate(ft uint32, v uint64) uint64 {
	sign := signBit(ft, v)
	switch {
	case isNaN(ft, v):
		if isSNaN(ft, v) {
			return quiet(ft, v)
		}
		return v
	case isZero(ft, v):
		return infinity(ft, sign)
	case sign:
		return defaultNaN(ft)
	case isInf(ft, v):
		return 0
	}
	frac, exp := fracExp(ft, v)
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
	var rexp int64
	if ft == ftSingle {
		rexp = floorDiv(380-exp, 2)
	} else {
		rexp = floorDiv(3068-exp, 2)
	}
	est := recipSqrtEstimate(scaled)
	if ft == ftSingle {
		return uint64(rexp&0xFF)<<23 | (est&0xFF)<<15
	}
	return uint64(rexp&0x7FF)<<52 | (est&0xFF)<<44
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && (a < 0) != (b < 0) {
		q--
	}
	return q
}

func b2u64(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

func infinity(ft uint32, sign bool) uint64 {
	if ft == ftSingle {
		return b2u64(sign)<<31 | 0x7F800000
	}
	return b2u64(sign)<<63 | 0x7FF0000000000000
}

// fpRecpX is FRECPX.
func fpRecpX(ft uint32, v uint64) uint64 {
	if isNaN(ft, v) {
		if isSNaN(ft, v) {
			return quiet(ft, v)
		}
		return v
	}
	if ft == ftSingle {
		exp := v >> 23 & 0xFF
		if exp == 0 {
			exp = 0xFE
		} else {
			exp = ^exp & 0xFF
		}
		return v&(1<<31) | exp<<23
	}
	exp := v >> 52 & 0x7FF
	if exp == 0 {
		exp = 0x7FE
	} else {
		exp = ^exp & 0x7FF
	}
	return v&(1<<63) | exp<<52
}

// fcvtxn converts a double to single, rounding to odd.
func fcvtxn(v uint64) uint64 {
	if isNaN64(v) {
		return v>>63<<31 | 0x7FC00000 | v>>29&0x3FFFFF
	}
	f := f64(v)
	t := float32(f)
	if float64(t) == f || math.IsInf(f, 0) {
		return b32(t)
	}
	// Truncate towards zero, then set the lowest bit.
	if math.Abs(float64(t)) > math.Abs(f) {
		t = math.Nextafter32(t, 0)
	}
	return b32(t) | 1
}

func (c *CPU) twoMiscFP(insn uint32, scalar bool) bool {
	q := insn>>30&1 != 0
	u := insn>>29&1 != 0
	a2 := insn>>23&1 != 0
	ft := insn >> 22 & 1
	opcode := insn >> 12 & 31
	rn := insn >> 5 & 31
	rd := insn & 31
	switch opcode {
	case 0x16: // FCVTN, FCVTXN: to the narrow half
		if a2 || u && ft == ftSingle {
			return c.undefined(insn)
		}
		if scalar {
			if !u {
				return c.undefined(insn)
			}
			c.V[rd] = [2]uint64{fcvtxn(c.V[rn][0]), 0}
			c.PC += 4
			return true
		}
		var r lanes
		if ft == ftSingle { // single to half
			a := c.get(rn, 32, 4)
			for i := 0; i < 4; i++ {
				r[i] = c.cvtToHalf(a[i], false)
			}
			c.putHalf(rd, 16, 4, &r, q)
		} else {
			a := c.get(rn, 64, 2)
			for i := 0; i < 2; i++ {
				if u {
					r[i] = fcvtxn(a[i])
				} else if isNaN64(a[i]) {
					r[i] = a[i]>>63<<31 | 0x7FC00000 | a[i]>>29&0x3FFFFF
				} else {
					r[i] = b32(float32(f64(a[i])))
				}
			}
			c.putHalf(rd, 32, 2, &r, q)
		}
		c.PC += 4
		return true
	case 0x17: // FCVTL: from the narrow half
		if a2 || u || scalar {
			return c.undefined(insn)
		}
		var r lanes
		if ft == ftSingle { // half to single
			all := c.get(rn, 16, 8)
			off := 0
			if q {
				off = 4
			}
			for i := 0; i < 4; i++ {
				r[i] = c.cvtFromHalf(all[off+i], false)
			}
			c.put(rd, 32, 4, &r)
		} else {
			all := c.get(rn, 32, 4)
			off := 0
			if q {
				off = 2
			}
			for i := 0; i < 2; i++ {
				v := all[off+i]
				if isNaN32(v) {
					r[i] = v>>31<<63 | 0x7FF8000000000000 | (v&0x3FFFFF)<<29
				} else {
					r[i] = b64(float64(f32(v)))
				}
			}
			c.put(rd, 64, 2, &r)
		}
		c.PC += 4
		return true
	}
	esize := uint32(32) << ft
	n := 64 / int(esize)
	if q {
		n *= 2
	}
	if scalar {
		n = 1
	} else if ft == ftDouble && !q {
		return c.undefined(insn)
	}
	m := ones(esize)
	mask := func(t bool) uint64 {
		if t {
			return m
		}
		return 0
	}
	a := c.get(rn, esize, n)
	var r lanes
	for i := 0; i < n; i++ {
		x := a[i]
		switch {
		case opcode == 0x0C && a2: // FCMGT #0, FCMGE #0
			if u {
				r[i] = mask(fpCmp(ft, x, 0, 1))
			} else {
				r[i] = mask(fpCmp(ft, x, 0, 2))
			}
		case opcode == 0x0D && a2: // FCMEQ #0, FCMLE #0
			if u {
				r[i] = mask(fpCmp(ft, x, 0, 3))
			} else {
				r[i] = mask(fpCmp(ft, x, 0, 0))
			}
		case opcode == 0x0E && a2 && !u: // FCMLT #0
			r[i] = mask(fpCmp(ft, x, 0, 4))
		case opcode == 0x0F && a2 && !scalar: // FABS, FNEG
			if u {
				r[i] = x ^ signMask(ft)
			} else {
				r[i] = x &^ signMask(ft)
			}
		case opcode == 0x18 && !scalar && !(u && a2): // FRINTN, FRINTP, FRINTA
			mode := uint32(0)
			if a2 {
				mode = 1
			} else if u {
				mode = 4
			}
			r[i] = fpRound(ft, x, mode)
		case opcode == 0x19 && !scalar: // FRINTM, FRINTZ, FRINTX, FRINTI
			mode := uint32(2)
			switch {
			case !u && a2:
				mode = 3
			case u:
				mode = 0
			}
			r[i] = fpRound(ft, x, mode)
		case opcode == 0x1A || opcode == 0x1B || opcode == 0x1C && !a2: // FCVT[NPMZA][SU]
			var mode uint32
			switch {
			case opcode == 0x1A && !a2:
				mode = 0
			case opcode == 0x1A:
				mode = 1
			case opcode == 0x1B && !a2:
				mode = 2
			case opcode == 0x1B:
				mode = 3
			default:
				mode = 4
			}
			r[i] = fpToInt(ft, x, mode, u, esize, 0)
		case opcode == 0x1C && a2 && !scalar && ft == ftSingle: // URECPE, URSQRTE
			if u {
				if x>>30 == 0 {
					r[i] = 0xFFFFFFFF
				} else {
					r[i] = recipSqrtEstimate(x>>23) << 23
				}
			} else {
				if x>>31 == 0 {
					r[i] = 0xFFFFFFFF
				} else {
					r[i] = recipEstimate(x>>23) << 23 & 0xFFFFFFFF
				}
			}
		case opcode == 0x1D && !a2: // SCVTF, UCVTF
			r[i] = intToFP(ft, x, u, esize, 0)
		case opcode == 0x1D && a2: // FRECPE, FRSQRTE
			if u {
				r[i] = fpRSqrtEstimate(ft, x)
			} else {
				r[i] = fpRecipEstimate(ft, x)
			}
		case opcode == 0x1F && a2 && u && !scalar: // FSQRT
			if isNaN(ft, x) {
				if isSNaN(ft, x) {
					r[i] = quiet(ft, x)
				} else {
					r[i] = x
				}
			} else if ft == ftSingle {
				r[i] = b32(float32(math.Sqrt(float64(f32(x)))))
			} else {
				r[i] = b64(math.Sqrt(f64(x)))
			}
		case opcode == 0x1F && a2 && !u && scalar: // FRECPX
			r[i] = fpRecpX(ft, x)
		default:
			return c.undefined(insn)
		}
	}
	c.put(rd, esize, n, &r)
	c.PC += 4
	return true
}

// FMLA, FMLS, FMUL, FMULX by element.
func (c *CPU) byElementFP(insn uint32, scalar bool) bool {
	q := insn>>30&1 != 0
	u := insn>>29&1 != 0
	if insn>>23&1 == 0 {
		return c.byElementFP16(insn, scalar)
	}
	ft := insn >> 22 & 1
	l := insn >> 21 & 1
	rm := insn >> 16 & 31
	opcode := insn >> 12 & 15
	h := insn >> 11 & 1
	rn := insn >> 5 & 31
	rd := insn & 31
	var index int
	if ft == ftSingle {
		index = int(h<<1 | l)
	} else {
		if l != 0 || (!q && !scalar) {
			return c.undefined(insn)
		}
		index = int(h)
	}
	esize := uint32(32) << ft
	n := 64 / int(esize)
	if q {
		n *= 2
	}
	if scalar {
		n = 1
	}
	b := c.elem(rm, index, esize)
	a := c.get(rn, esize, n)
	d := c.get(rd, esize, n)
	var r lanes
	for i := 0; i < n; i++ {
		switch {
		case opcode == 1:
			r[i] = fpMulAdd(ft, d[i], a[i], b)
		case opcode == 5:
			r[i] = fpMulAdd(ft, d[i], a[i]^signMask(ft), b)
		case opcode == 9 && u:
			r[i] = fpMulX(ft, a[i], b)
		default:
			r[i] = fpMul(ft, a[i], b)
		}
	}
	c.put(rd, esize, n, &r)
	c.PC += 4
	return true
}
