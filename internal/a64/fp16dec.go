package a64

import "math"

// Decoding of the half-precision (FEAT_FP16) instructions.

func (c *CPU) h(r uint32) uint64 { return c.V[r][0] & 0xFFFF }

// fpScalarHalf is the scalar floating-point group for ftype half.
func (c *CPU) fpScalarHalf(insn uint32) bool {
	rd, rn, rm := insn&31, insn>>5&31, insn>>16&31
	conv := insn>>24&1 == 0 && (insn>>21&1 == 0 || insn>>10&63 == 0)
	if insn>>31 != 0 && !conv {
		return c.undefined(insn)
	}
	switch {
	case insn>>24&1 != 0: // FMADD, FMSUB, FNMADD, FNMSUB
		a, n, m := c.h(insn>>10&31), c.h(rn), c.h(rm)
		op := insn>>21&1<<1 | insn>>15&1
		if op == 1 || op == 2 {
			n ^= 0x8000
		}
		if op >= 2 {
			a ^= 0x8000
		}
		c.setV(rd, c.hMulAdd(a, n, m))
	case insn>>21&1 == 0:
		return c.fpFixedHalf(insn, rd, rn)
	case insn>>10&3 == 1: // FCCMP, FCCMPE
		if holds(insn>>12&15, c.NZCV) {
			c.NZCV = cmpNZCV[c.hCompare(c.h(rn), c.h(rm), insn>>4&1 != 0)]
		} else {
			c.NZCV = uint64(insn&15) << 28
		}
	case insn>>10&3 == 2: // 2 source
		a, b := c.h(rn), c.h(rm)
		var r uint64
		switch insn >> 12 & 15 {
		case 0:
			r = c.hMul(a, b, false)
		case 1:
			r = c.hDiv(a, b)
		case 2:
			r = c.hAdd(a, b, false)
		case 3:
			r = c.hAdd(a, b, true)
		case 4:
			r = c.hMaxMin(a, b, true, false)
		case 5:
			r = c.hMaxMin(a, b, false, false)
		case 6:
			r = c.hMaxMin(a, b, true, true)
		case 7:
			r = c.hMaxMin(a, b, false, true)
		case 8: // FNMUL
			r = c.hMul(a, b, false) ^ 0x8000
		default:
			return c.undefined(insn)
		}
		c.setV(rd, r)
	case insn>>10&3 == 3: // FCSEL
		if holds(insn>>12&15, c.NZCV) {
			c.setV(rd, c.h(rn))
		} else {
			c.setV(rd, c.h(rm))
		}
	case insn>>10&7 == 4: // FMOV (immediate)
		if insn>>5&31 != 0 {
			return c.undefined(insn)
		}
		c.setV(rd, vfpExpandImm(insn>>13&0xFF, ftHalf))
	case insn>>10&15 == 8: // FCMP, FCMPE
		if insn>>14&3 != 0 || insn&7 != 0 {
			return c.undefined(insn)
		}
		b := c.h(rm)
		if insn>>3&1 != 0 {
			b = 0
		}
		c.NZCV = cmpNZCV[c.hCompare(c.h(rn), b, insn>>4&1 != 0)]
	case insn>>10&31 == 16: // 1 source
		opc := insn >> 15 & 63
		a := c.h(rn)
		var r uint64
		switch {
		case opc>>2 == 1: // FCVT
			return c.fp1(insn, ftHalf, rd, rn)
		case opc == 0:
			r = a
		case opc == 1:
			r = a &^ 0x8000
		case opc == 2:
			r = a ^ 0x8000
		case opc == 3:
			r = c.hSqrt(a)
		case opc >= 8 && opc <= 12: // FRINTN, P, M, Z, A
			r = c.hRoundInt(a, opc-8, false)
		case opc == 14: // FRINTX
			r = c.hRoundInt(a, c.rmode(), true)
		case opc == 15: // FRINTI
			r = c.hRoundInt(a, c.rmode(), false)
		default:
			return c.undefined(insn)
		}
		c.setV(rd, r)
	case insn>>10&63 == 0:
		return c.fpIntHalf(insn, rd, rn)
	default:
		return c.undefined(insn)
	}
	c.PC += 4
	return true
}

// Conversions between half precision and general registers.
func (c *CPU) fpIntHalf(insn, rd, rn uint32) bool {
	sf := insn>>31 != 0
	rmode := insn >> 19 & 3
	opc := insn >> 16 & 7
	n := uint32(32)
	if sf {
		n = 64
	}
	switch {
	case opc == 6 && rmode == 0: // FMOV Wd/Xd, Hn
		c.setX(rd, c.h(rn))
	case opc == 7 && rmode == 0: // FMOV Hd, Wn/Xn
		c.setV(rd, c.x(rn)&0xFFFF)
	case opc == 2 || opc == 3: // SCVTF, UCVTF
		if rmode != 0 {
			return c.undefined(insn)
		}
		c.setV(rd, c.intToHalf(c.x(rn), opc == 3, n, 0))
	case opc <= 1 || opc == 4 || opc == 5: // FCVT[NPMZA][SU]
		mode := rmode
		if opc >= 4 {
			if rmode != 0 {
				return c.undefined(insn)
			}
			mode = rnTiesAway
		}
		c.setR(rd, c.hToInt(c.h(rn), mode, opc&1 != 0, n, 0), sf)
	default:
		return c.undefined(insn)
	}
	c.PC += 4
	return true
}

// Conversions between half precision and fixed point.
func (c *CPU) fpFixedHalf(insn, rd, rn uint32) bool {
	sf := insn>>31 != 0
	rmode := insn >> 19 & 3
	opc := insn >> 16 & 7
	scale := insn >> 10 & 63
	if !sf && scale < 32 {
		return c.undefined(insn)
	}
	n := uint32(32)
	if sf {
		n = 64
	}
	fbits := 64 - scale
	switch {
	case rmode == 0 && (opc == 2 || opc == 3):
		c.setV(rd, c.intToHalf(c.x(rn), opc == 3, n, fbits))
	case rmode == 3 && opc <= 1:
		c.setR(rd, c.hToInt(c.h(rn), rnZero, opc == 1, n, fbits), sf)
	default:
		return c.undefined(insn)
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

// Advanced SIMD three same (FP16), vector and scalar.
func (c *CPU) threeSameFP16(insn uint32, scalar bool) bool {
	if !c.Feat.FP16 {
		return c.undefined(insn)
	}
	q := insn>>30&1 != 0
	u := insn>>29&1 != 0
	a2 := insn>>23&1 != 0
	rm := insn >> 16 & 31
	opc := insn >> 11 & 7
	rn := insn >> 5 & 31
	rd := insn & 31
	n := 4
	if q {
		n = 8
	}
	key := b2u(u)<<4 | b2u(a2)<<3 | opc
	if scalar {
		n = 1
		switch key {
		case 0x03, 0x04, 0x07, 0x0F, 0x14, 0x15, 0x1A, 0x1C, 0x1D:
		default:
			return c.undefined(insn)
		}
	}
	a, b, d := c.get(rn, 16, n), c.get(rm, 16, n), c.get(rd, 16, n)
	var r lanes
	if u && (opc == 0 || opc == 6 || opc == 2 && !a2) { // pairwise
		var cat [16]uint64
		copy(cat[:n], a[:n])
		copy(cat[n:], b[:n])
		for i := 0; i < n; i++ {
			x, y := cat[2*i], cat[2*i+1]
			switch opc {
			case 0:
				r[i] = c.hMaxMin(x, y, !a2, true)
			case 2:
				r[i] = c.hAdd(x, y, false)
			default:
				r[i] = c.hMaxMin(x, y, !a2, false)
			}
		}
		c.put(rd, 16, n, &r)
		c.PC += 4
		return true
	}
	switch key {
	case 0x00, 0x08, 0x01, 0x09, 0x02, 0x0A, 0x03, 0x04, 0x06, 0x0E, 0x07, 0x0F,
		0x13, 0x14, 0x1C, 0x15, 0x1D, 0x1A, 0x17:
	default:
		return c.undefined(insn)
	}
	for i := 0; i < n; i++ {
		x, y := a[i], b[i]
		switch key {
		case 0x00, 0x08: // FMAXNM, FMINNM
			r[i] = c.hMaxMin(x, y, !a2, true)
		case 0x01, 0x09: // FMLA, FMLS
			if a2 {
				x ^= 0x8000
			}
			r[i] = c.hMulAdd(d[i], x, y)
		case 0x02, 0x0A: // FADD, FSUB
			r[i] = c.hAdd(x, y, a2)
		case 0x03: // FMULX
			r[i] = c.hMul(x, y, true)
		case 0x04: // FCMEQ
			r[i] = hmask(c.hCompare(x, y, false) == 1)
		case 0x06, 0x0E: // FMAX, FMIN
			r[i] = c.hMaxMin(x, y, !a2, false)
		case 0x07: // FRECPS
			r[i] = c.hStep(x, y, 2)
		case 0x0F: // FRSQRTS
			r[i] = c.hStep(x, y, 3)
		case 0x13: // FMUL
			r[i] = c.hMul(x, y, false)
		case 0x14: // FCMGE
			rel := c.hCompare(x, y, true)
			r[i] = hmask(rel == 1 || rel == 2)
		case 0x1C: // FCMGT
			r[i] = hmask(c.hCompare(x, y, true) == 2)
		case 0x15, 0x1D: // FACGE, FACGT
			rel := c.hCompare(x&^0x8000, y&^0x8000, true)
			if a2 {
				r[i] = hmask(rel == 2)
			} else {
				r[i] = hmask(rel == 1 || rel == 2)
			}
		case 0x1A: // FABD
			r[i] = c.hAdd(x, y, true) &^ 0x8000
		case 0x17: // FDIV
			r[i] = c.hDiv(x, y)
		}
	}
	c.put(rd, 16, n, &r)
	c.PC += 4
	return true
}

// Advanced SIMD two-register miscellaneous (FP16), vector and scalar.
func (c *CPU) twoMiscFP16(insn uint32, scalar bool) bool {
	if !c.Feat.FP16 {
		return c.undefined(insn)
	}
	q := insn>>30&1 != 0
	u := insn>>29&1 != 0
	a2 := insn>>23&1 != 0
	opcode := insn >> 12 & 31
	rn := insn >> 5 & 31
	rd := insn & 31
	n := 4
	if q {
		n = 8
	}
	if scalar {
		n = 1
	}
	ok := false
	switch opcode {
	case 0x0C, 0x0D: // FCMGT, FCMGE, FCMEQ, FCMLE #0
		ok = a2
	case 0x0E: // FCMLT #0
		ok = a2 && !u
	case 0x0F: // FABS, FNEG
		ok = a2 && !scalar
	case 0x18: // FRINTN, FRINTP, FRINTA
		ok = !scalar && !(u && a2)
	case 0x19: // FRINTM, FRINTZ, FRINTX, FRINTI
		ok = !scalar
	case 0x1A, 0x1B: // FCVT[NPMZ][SU]
		ok = true
	case 0x1C: // FCVTA[SU]
		ok = !a2
	case 0x1D: // SCVTF, UCVTF, FRECPE, FRSQRTE
		ok = true
	case 0x1F: // FSQRT, FRECPX
		ok = a2 && (u && !scalar || !u && scalar)
	}
	if !ok {
		return c.undefined(insn)
	}
	a := c.get(rn, 16, n)
	var r lanes
	for i := 0; i < n; i++ {
		x := a[i]
		switch opcode {
		case 0x0C, 0x0D, 0x0E:
			rel := c.hCompare(x, 0, opcode != 0x0D || u)
			switch {
			case opcode == 0x0C && !u: // FCMGT
				r[i] = hmask(rel == 2)
			case opcode == 0x0C: // FCMGE
				r[i] = hmask(rel == 1 || rel == 2)
			case opcode == 0x0D && !u: // FCMEQ
				r[i] = hmask(rel == 1)
			case opcode == 0x0D: // FCMLE
				r[i] = hmask(rel == 0 || rel == 1)
			default: // FCMLT
				r[i] = hmask(rel == 0)
			}
		case 0x0F:
			if u {
				r[i] = x ^ 0x8000
			} else {
				r[i] = x &^ 0x8000
			}
		case 0x18:
			mode := uint32(rnTiesEven)
			if a2 {
				mode = rnPlusInf
			} else if u {
				mode = rnTiesAway
			}
			r[i] = c.hRoundInt(x, mode, false)
		case 0x19:
			switch {
			case !u && !a2:
				r[i] = c.hRoundInt(x, rnMinusInf, false)
			case !u:
				r[i] = c.hRoundInt(x, rnZero, false)
			default: // FRINTX, FRINTI
				r[i] = c.hRoundInt(x, c.rmode(), !a2)
			}
		case 0x1A, 0x1B, 0x1C:
			mode := uint32(rnTiesAway)
			switch {
			case opcode == 0x1A && !a2:
				mode = rnTiesEven
			case opcode == 0x1A:
				mode = rnPlusInf
			case opcode == 0x1B && !a2:
				mode = rnMinusInf
			case opcode == 0x1B:
				mode = rnZero
			}
			r[i] = c.hToInt(x, mode, u, 16, 0)
		case 0x1D:
			switch {
			case !a2:
				r[i] = c.intToHalf(x, u, 16, 0)
			case u:
				r[i] = c.hRSqrtEstimate(x)
			default:
				r[i] = c.hRecipEstimate(x)
			}
		case 0x1F:
			if u {
				r[i] = c.hSqrt(x)
			} else {
				r[i] = c.hRecpX(x)
			}
		}
	}
	c.put(rd, 16, n, &r)
	c.PC += 4
	return true
}

// acrossLanesFP16 is FMAXNMV, FMINNMV, FMAXV, FMINV on halves.
func (c *CPU) acrossLanesFP16(insn uint32) bool {
	size := insn >> 22 & 3
	if !c.Feat.FP16 || size&1 != 0 {
		return c.undefined(insn)
	}
	n := 4
	if insn>>30&1 != 0 {
		n = 8
	}
	num := insn>>12&31 == 0x0C
	isMax := size == 0
	a := c.get(insn>>5&31, 16, n)
	// Reduce recursively, halves first.
	var reduce func(lo, k int) uint64
	reduce = func(lo, k int) uint64 {
		if k == 1 {
			return a[lo]
		}
		x := reduce(lo, k/2)
		y := reduce(lo+k/2, k/2)
		return c.hMaxMin(x, y, isMax, num)
	}
	c.V[insn&31] = [2]uint64{reduce(0, n), 0}
	c.PC += 4
	return true
}

// scalarPairwiseFP16 is FADDP, FMAXP, FMINP, FMAXNMP, FMINNMP (scalar) on
// halves.
func (c *CPU) scalarPairwiseFP16(insn uint32) bool {
	size := insn >> 22 & 3
	opcode := insn >> 12 & 31
	if !c.Feat.FP16 || size&1 != 0 || opcode == 0x0D && size != 0 {
		return c.undefined(insn)
	}
	v := c.V[insn>>5&31][0]
	x, y := v&0xFFFF, v>>16&0xFFFF
	var r uint64
	switch opcode {
	case 0x0C:
		r = c.hMaxMin(x, y, size == 0, true)
	case 0x0D:
		r = c.hAdd(x, y, false)
	case 0x0F:
		r = c.hMaxMin(x, y, size == 0, false)
	default:
		return c.undefined(insn)
	}
	c.V[insn&31] = [2]uint64{r, 0}
	c.PC += 4
	return true
}

// byElementFP16 is FMLA, FMLS, FMUL, FMULX by element on halves.
func (c *CPU) byElementFP16(insn uint32, scalar bool) bool {
	if !c.Feat.FP16 || insn>>22&1 != 0 {
		return c.undefined(insn)
	}
	u := insn>>29&1 != 0
	opcode := insn >> 12 & 15
	if u && opcode != 9 {
		return c.undefined(insn)
	}
	index := int(insn>>11&1<<2 | insn>>21&1<<1 | insn>>20&1)
	rm := insn >> 16 & 15
	rn := insn >> 5 & 31
	rd := insn & 31
	n := 4
	if insn>>30&1 != 0 {
		n = 8
	}
	if scalar {
		n = 1
	}
	b := c.elem(rm, index, 16)
	a, d := c.get(rn, 16, n), c.get(rd, 16, n)
	var r lanes
	for i := 0; i < n; i++ {
		switch opcode {
		case 1:
			r[i] = c.hMulAdd(d[i], a[i], b)
		case 5:
			r[i] = c.hMulAdd(d[i], a[i]^0x8000, b)
		default:
			r[i] = c.hMul(a[i], b, u)
		}
	}
	c.put(rd, 16, n, &r)
	c.PC += 4
	return true
}

// fmlal is FMLAL, FMLSL, FMLAL2, FMLSL2 (FEAT_FHM): halves from the lower
// (or, for the "2" forms, upper) half of the operands, multiplied and
// added to single-precision lanes, fused. index < 0 is the vector form.
func (c *CPU) fmlal(insn uint32, sub, upper bool, index int) bool {
	if !c.Feat.FHM {
		return c.undefined(insn)
	}
	rm, rn, rd := insn>>16&31, insn>>5&31, insn&31
	n := 2
	if insn>>30&1 != 0 {
		n = 4
	}
	off := 0
	if upper {
		off = n
	}
	var r lanes
	for i := 0; i < n; i++ {
		x := c.elem(rn, off+i, 16)
		var y uint64
		if index < 0 {
			y = c.elem(rm, off+i, 16)
		} else {
			y = c.elem(rm&15, index, 16)
		}
		if sub {
			x ^= 0x8000
		}
		r[i] = c.mulAddH(c.elem(rd, i, 32), x, y)
	}
	c.put(rd, 32, n, &r)
	c.PC += 4
	return true
}

// mulAddH is FPMulAddH: the single a + the product of halves x and y.
func (c *CPU) mulAddH(a, x, y uint64) uint64 {
	// FPProcessNaNs3H: NaNs of the halves are converted.
	nan32 := func(v uint64) uint64 {
		if v&0x400000 == 0 {
			c.FPSR |= fpsrIOC
		}
		if c.FPCR&fpcrDN != 0 {
			return defaultNaN32
		}
		return v | 0x400000
	}
	hNaN := func(v uint64) uint64 {
		v = c.hNaN(v)
		return v>>15<<31 | 0x7FC00000 | (v&0x1FF)<<13
	}
	// The addend is unpacked first: Input Denormal comes with any result.
	av := float64(f32(a))
	if a&0x7F800000 == 0 && a&0x7FFFFF != 0 && c.FPCR&fpcrFZ != 0 {
		c.FPSR |= fpsrIDC
		av = fmtZero(a>>31 != 0)
	}
	switch {
	case isSNaN32(a):
		return nan32(a)
	case hIsSNaN(x):
		return hNaN(x)
	case hIsSNaN(y):
		return hNaN(y)
	}
	if !hIsNaN(x) && !hIsNaN(y) {
		xv, yv := c.hval(x), c.hval(y)
		if isNaN32(a) {
			if math.IsInf(xv, 0) && yv == 0 || xv == 0 && math.IsInf(yv, 0) {
				return c.invalid(fmtSingle)
			}
			return nan32(a)
		}
		return c.mulAddVal(av, xv, yv, fmtSingle)
	}
	switch {
	case isNaN32(a):
		return nan32(a)
	case hIsNaN(x):
		return hNaN(x)
	}
	return hNaN(y)
}
