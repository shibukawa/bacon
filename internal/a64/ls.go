package a64

// Loads and stores.

func (c *CPU) loadStore(insn uint32) bool {
	switch {
	case insn&0x3F000000 == 0x08000000:
		return c.exclusive(insn)
	case insn&0xBFBF0000 == 0x0C000000, insn&0xBFA00000 == 0x0C800000:
		return c.simdMultiple(insn)
	case insn&0xBF9F0000 == 0x0D000000, insn&0xBF800000 == 0x0D800000:
		return c.simdSingle(insn)
	case insn&0x3F200C00 == 0x19000000:
		return c.rcpcUnscaled(insn)
	case insn&0x3B000000 == 0x18000000:
		return c.literal(insn)
	case insn&0x3A000000 == 0x28000000:
		return c.pair(insn)
	case insn&0x3A000000 == 0x38000000:
		return c.register(insn)
	}
	return c.undefined(insn)
}

// base returns the base register value; an SP base must be 16-byte aligned.
func (c *CPU) base(rn uint32) (uint64, bool) {
	if rn == 31 {
		if c.SP&15 != 0 {
			return 0, c.spAlign()
		}
		return c.SP, true
	}
	return c.X[rn], true
}

func (c *CPU) literal(insn uint32) bool {
	opc := insn >> 30
	v := insn>>26&1 != 0
	rt := insn & 31
	addr := c.PC + signExtend(uint64(insn>>5&0x7FFFF)<<2, 21)
	if v {
		switch opc {
		case 0:
			x, ok := c.load(addr, 4)
			if !ok {
				return false
			}
			c.V[rt] = [2]uint64{x, 0}
		case 1:
			x, ok := c.load(addr, 8)
			if !ok {
				return false
			}
			c.V[rt] = [2]uint64{x, 0}
		case 2:
			lo, hi, ok := c.load128(addr)
			if !ok {
				return false
			}
			c.V[rt] = [2]uint64{lo, hi}
		default:
			return c.undefined(insn)
		}
	} else {
		switch opc {
		case 0:
			x, ok := c.load(addr, 4)
			if !ok {
				return false
			}
			c.setX(rt, x)
		case 1:
			x, ok := c.load(addr, 8)
			if !ok {
				return false
			}
			c.setX(rt, x)
		case 2:
			x, ok := c.load(addr, 4)
			if !ok {
				return false
			}
			c.setX(rt, signExtend(x, 32))
		case 3: // PRFM
		}
	}
	c.PC += 4
	return true
}

// Load/store register: unsigned offset, unscaled, pre/post-index,
// unprivileged, register offset; and the LSE atomics.
func (c *CPU) register(insn uint32) bool {
	size := insn >> 30
	v := insn>>26&1 != 0
	opc := insn >> 22 & 3
	rn := insn >> 5 & 31
	rt := insn & 31
	var offset uint64
	wback, post := false, false
	if insn>>24&1 != 0 { // unsigned immediate
		scale := size
		if v && opc&2 != 0 {
			scale = 4
		}
		offset = uint64(insn>>10&0xFFF) << scale
	} else if insn>>21&1 == 0 {
		offset = signExtend(uint64(insn>>12&0x1FF), 9)
		switch insn >> 10 & 3 {
		case 1:
			wback, post = true, true
		case 2: // unprivileged: no SIMD form, no prefetch
			if v || size == 3 && opc == 2 {
				return c.undefined(insn)
			}
		case 3:
			wback = true
		}
		if wback && !v && size == 3 && opc == 2 {
			return c.undefined(insn) // no prefetch with writeback
		}
	} else {
		switch insn >> 10 & 3 {
		case 0:
			return c.atomic(insn)
		case 2: // register offset
			option := insn >> 13 & 7
			if option&2 == 0 {
				return c.undefined(insn)
			}
			shift := uint32(0)
			if insn>>12&1 != 0 {
				shift = size
				if v && opc&2 != 0 {
					shift = 4
				}
			}
			offset = extendReg(c.x(insn>>16&31), option, shift)
		default:
			return c.undefined(insn) // LDRAA, LDRAB
		}
	}
	addr, ok := c.base(rn)
	if !ok {
		return false
	}
	if !post {
		addr += offset
	}
	if v {
		if !c.simdRegister(insn, size, opc, rt, addr) {
			return false
		}
	} else {
		bytes := 1 << size
		switch {
		case opc == 0: // STR
			if !c.store(addr, bytes, c.x(rt)) {
				return false
			}
		case opc == 1: // LDR
			x, ok := c.load(addr, bytes)
			if !ok {
				return false
			}
			c.setX(rt, x)
		case size == 3 && opc == 2: // PRFM, PRFUM
		case size == 2 && opc == 3, size == 3:
			return c.undefined(insn)
		default: // LDRS*
			x, ok := c.load(addr, bytes)
			if !ok {
				return false
			}
			x = signExtend(x, uint32(bytes*8))
			if opc == 3 {
				x = uint64(uint32(x))
			}
			c.setX(rt, x)
		}
	}
	if wback {
		if post {
			addr += offset
		}
		c.setXSP(rn, addr)
	}
	c.PC += 4
	return true
}

func (c *CPU) simdRegister(insn, size, opc, rt uint32, addr uint64) bool {
	if opc&2 != 0 {
		if size != 0 {
			return c.undefined(insn)
		}
		if opc&1 != 0 {
			lo, hi, ok := c.load128(addr)
			if !ok {
				return false
			}
			c.V[rt] = [2]uint64{lo, hi}
			return true
		}
		return c.store128(addr, c.V[rt][0], c.V[rt][1])
	}
	bytes := 1 << size
	if opc&1 != 0 {
		x, ok := c.load(addr, bytes)
		if !ok {
			return false
		}
		c.V[rt] = [2]uint64{x, 0}
		return true
	}
	return c.store(addr, bytes, c.V[rt][0])
}

// LDAPUR, STLUR (FEAT_LRCPC2): plain loads and stores here.
func (c *CPU) rcpcUnscaled(insn uint32) bool {
	if !c.Feat.RCPC {
		return c.undefined(insn)
	}
	size := insn >> 30
	opc := insn >> 22 & 3
	rt := insn & 31
	addr, ok := c.base(insn >> 5 & 31)
	if !ok {
		return false
	}
	addr += signExtend(uint64(insn>>12&0x1FF), 9)
	bytes := 1 << size
	switch {
	case opc == 0:
		fence()
		if !c.store(addr, bytes, c.x(rt)) {
			return false
		}
	case opc == 1:
		x, ok := c.load(addr, bytes)
		if !ok {
			return false
		}
		fence()
		c.setX(rt, x)
	case size == 3 || (size == 2 && opc == 3):
		return c.undefined(insn)
	default:
		x, ok := c.load(addr, bytes)
		if !ok {
			return false
		}
		fence()
		x = signExtend(x, uint32(bytes*8))
		if opc == 3 {
			x = uint64(uint32(x))
		}
		c.setX(rt, x)
	}
	c.PC += 4
	return true
}

// Load/store pair.
func (c *CPU) pair(insn uint32) bool {
	opc := insn >> 30
	v := insn>>26&1 != 0
	l := insn>>22&1 != 0
	rn := insn >> 5 & 31
	rt := insn & 31
	rt2 := insn >> 10 & 31
	var scale uint32
	signed := false
	if v {
		if opc == 3 {
			return c.undefined(insn)
		}
		scale = 2 + opc
	} else {
		switch opc {
		case 0:
			scale = 2
		case 1:
			if !l || insn>>23&3 == 0 {
				return c.undefined(insn) // STGP; no LDNPSW
			}
			scale, signed = 2, true
		case 2:
			scale = 3
		default:
			return c.undefined(insn)
		}
	}
	offset := signExtend(uint64(insn>>15&0x7F), 7) << scale
	wback, post := false, false
	switch insn >> 23 & 3 {
	case 1:
		wback, post = true, true
	case 3:
		wback = true
	}
	addr, ok := c.base(rn)
	if !ok {
		return false
	}
	if !post {
		addr += offset
	}
	bytes := 1 << scale
	if l {
		if !c.checkRead(addr, 2*bytes) {
			return false
		}
		if v {
			if bytes == 16 {
				lo1, hi1, _ := c.load128(addr)
				lo2, hi2, _ := c.load128(addr + 16)
				c.V[rt] = [2]uint64{lo1, hi1}
				c.V[rt2] = [2]uint64{lo2, hi2}
			} else {
				a, _ := c.load(addr, bytes)
				b, _ := c.load(addr+uint64(bytes), bytes)
				c.V[rt] = [2]uint64{a, 0}
				c.V[rt2] = [2]uint64{b, 0}
			}
		} else {
			a, _ := c.load(addr, bytes)
			b, _ := c.load(addr+uint64(bytes), bytes)
			if signed {
				a, b = signExtend(a, 32), signExtend(b, 32)
			}
			c.setX(rt, a)
			c.setX(rt2, b)
		}
	} else {
		if !c.checkWrite(addr, 2*bytes) {
			return false
		}
		if v {
			if bytes == 16 {
				c.store128(addr, c.V[rt][0], c.V[rt][1])
				c.store128(addr+16, c.V[rt2][0], c.V[rt2][1])
			} else {
				c.store(addr, bytes, c.V[rt][0])
				c.store(addr+uint64(bytes), bytes, c.V[rt2][0])
			}
		} else {
			// Read both first: STP x0, x1, [x0] stores the old x0.
			a, b := c.x(rt), c.x(rt2)
			c.store(addr, bytes, a)
			c.store(addr+uint64(bytes), bytes, b)
		}
	}
	if wback {
		if post {
			addr += offset
		}
		c.setXSP(rn, addr)
	}
	c.PC += 4
	return true
}

// Load/store exclusive, load-acquire/store-release, compare and swap.
func (c *CPU) exclusive(insn uint32) bool {
	size := insn >> 30
	o2 := insn >> 23 & 1
	l := insn>>22&1 != 0
	o1 := insn >> 21 & 1
	rs := insn >> 16 & 31
	_ = insn >> 15 & 1 // o0: release; every store here is ordered
	rt2 := insn >> 10 & 31
	rn := insn >> 5 & 31
	rt := insn & 31
	addr, ok := c.base(rn)
	if !ok {
		return false
	}
	switch {
	case o2 == 0 && o1 == 0: // LDXR, LDAXR, STXR, STLXR
		bytes := 1 << size
		if addr&uint64(bytes-1) != 0 {
			return c.alignFault(addr, !l)
		}
		if l {
			x, ok := c.loadAtomic(addr, bytes)
			if !ok {
				return false
			}
			c.exclAddr, c.exclSize, c.exclVal, c.exclValid = addr, bytes, [2]uint64{x}, true
			c.setX(rt, x)
		} else {
			if !c.checkWrite(addr, bytes) {
				return false
			}
			status := uint64(1)
			if c.exclValid && c.exclAddr == addr && c.exclSize == bytes &&
				c.cas(addr, bytes, c.exclVal[0], c.x(rt)) {
				status = 0
			}
			c.exclValid = false
			c.setX(rs, status)
		}
	case o2 == 0 && o1 == 1 && size >= 2: // LDXP, LDAXP, STXP, STLXP
		bytes := 4 << (size & 1)
		total := 2 * bytes
		if addr&uint64(total-1) != 0 {
			return c.alignFault(addr, !l)
		}
		if l {
			if bytes == 4 {
				x, ok := c.loadAtomic(addr, 8)
				if !ok {
					return false
				}
				c.exclAddr, c.exclSize, c.exclVal, c.exclValid = addr, 8, [2]uint64{x}, true
				c.setX(rt, uint64(uint32(x)))
				c.setX(rt2, x>>32)
			} else {
				lo, hi, ok := c.load128Atomic(addr)
				if !ok {
					return false
				}
				c.exclAddr, c.exclSize, c.exclVal, c.exclValid = addr, 16, [2]uint64{lo, hi}, true
				c.setX(rt, lo)
				c.setX(rt2, hi)
			}
		} else {
			if !c.checkWrite(addr, total) {
				return false
			}
			status := uint64(1)
			if c.exclValid && c.exclAddr == addr && c.exclSize == total {
				if bytes == 4 {
					if c.cas(addr, 8, c.exclVal[0], uint64(uint32(c.x(rt)))|c.x(rt2)<<32) {
						status = 0
					}
				} else if c.cas128(addr, c.exclVal, [2]uint64{c.x(rt), c.x(rt2)}) {
					status = 0
				}
			}
			c.exclValid = false
			c.setX(rs, status)
		}
	case o2 == 0 && o1 == 1: // CASP
		if !c.Feat.LSE || rt&1 != 0 || rs&1 != 0 || rt2 != 31 {
			return c.undefined(insn)
		}
		bytes := 4 << (size & 1)
		total := 2 * bytes
		if addr&uint64(total-1) != 0 {
			return c.alignFault(addr, true)
		}
		if !c.checkWrite(addr, total) {
			return false
		}
		if bytes == 4 {
			old := uint64(uint32(c.x(rs))) | c.x(rs+1)<<32
			nw := uint64(uint32(c.x(rt))) | c.x(rt+1)<<32
			cur := c.casValue(addr, 8, old, nw)
			c.setX(rs, uint64(uint32(cur)))
			c.setX(rs+1, cur>>32)
		} else {
			cur := c.cas128Value(addr, [2]uint64{c.x(rs), c.x(rs + 1)}, [2]uint64{c.x(rt), c.x(rt + 1)})
			c.setX(rs, cur[0])
			c.setX(rs+1, cur[1])
		}
	case o2 == 1 && o1 == 0: // LDAR, LDLAR, STLR, STLLR
		bytes := 1 << size
		if addr&uint64(bytes-1) != 0 {
			return c.alignFault(addr, !l)
		}
		if l {
			x, ok := c.loadAtomic(addr, bytes)
			if !ok {
				return false
			}
			c.setX(rt, x)
		} else if !c.storeAtomic(addr, bytes, c.x(rt)) {
			return false
		}
	default: // CAS
		if !c.Feat.LSE || rt2 != 31 {
			return c.undefined(insn)
		}
		bytes := 1 << size
		if addr&uint64(bytes-1) != 0 {
			return c.alignFault(addr, true)
		}
		if !c.checkWrite(addr, bytes) {
			return false
		}
		old := c.x(rs) & ones(uint32(bytes*8))
		cur := c.casValue(addr, bytes, old, c.x(rt))
		c.setX(rs, cur)
	}
	c.PC += 4
	return true
}

// LSE atomic memory operations: LDADD..LDUMIN, SWP, and LDAPR.
func (c *CPU) atomic(insn uint32) bool {
	if insn>>26&1 != 0 {
		return c.undefined(insn)
	}
	size := insn >> 30
	rs := insn >> 16 & 31
	o3 := insn >> 15 & 1
	opc := insn >> 12 & 7
	rn := insn >> 5 & 31
	rt := insn & 31
	bytes := 1 << size
	addr, ok := c.base(rn)
	if !ok {
		return false
	}
	if o3 == 1 && opc == 4 { // LDAPR
		if !c.Feat.RCPC || insn>>23&1 != 1 || insn>>22&1 != 0 || rs != 31 {
			return c.undefined(insn)
		}
		if addr&uint64(bytes-1) != 0 {
			return c.alignFault(addr, false)
		}
		x, ok := c.loadAtomic(addr, bytes)
		if !ok {
			return false
		}
		c.setX(rt, x)
		c.PC += 4
		return true
	}
	if !c.Feat.LSE || (o3 == 1 && opc != 0) {
		return c.undefined(insn)
	}
	if addr&uint64(bytes-1) != 0 {
		return c.alignFault(addr, true)
	}
	if !c.checkWrite(addr, bytes) {
		return false
	}
	nbits := uint32(bytes * 8)
	operand := c.x(rs) & ones(nbits)
	op := func(old uint64) uint64 {
		if o3 == 1 {
			return operand // SWP
		}
		switch opc {
		case 0:
			return old + operand
		case 1:
			return old &^ operand
		case 2:
			return old ^ operand
		case 3:
			return old | operand
		case 4: // SMAX
			if int64(signExtend(old, nbits)) > int64(signExtend(operand, nbits)) {
				return old
			}
			return operand
		case 5: // SMIN
			if int64(signExtend(old, nbits)) < int64(signExtend(operand, nbits)) {
				return old
			}
			return operand
		case 6: // UMAX
			if old > operand {
				return old
			}
			return operand
		default: // UMIN
			if old < operand {
				return old
			}
			return operand
		}
	}
	old := c.rmw(addr, bytes, op)
	c.setX(rt, old)
	c.PC += 4
	return true
}
