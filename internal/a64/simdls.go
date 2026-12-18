package a64

import "hash/crc32"

// Vector elements. esize is in bits (8, 16, 32, 64).

func (c *CPU) elem(r uint32, idx int, esize uint32) uint64 {
	pos := uint32(idx) * esize
	v := c.V[r][pos/64] >> (pos % 64)
	return v & ones(esize)
}

func (c *CPU) setElem(r uint32, idx int, esize uint32, v uint64) {
	pos := uint32(idx) * esize
	m := ones(esize) << (pos % 64)
	h := &c.V[r][pos/64]
	*h = *h&^m | v<<(pos%64)&m
}

// AdvSIMD load/store multiple structures (LD1-LD4, ST1-ST4).
func (c *CPU) simdMultiple(insn uint32) bool {
	q := insn>>30&1 != 0
	l := insn>>22&1 != 0
	post := insn>>23&1 != 0
	rm := insn >> 16 & 31
	opcode := insn >> 12 & 15
	size := insn >> 10 & 3
	rn := insn >> 5 & 31
	rt := insn & 31
	var rpt, selem int
	switch opcode {
	case 0:
		rpt, selem = 1, 4
	case 2:
		rpt, selem = 4, 1
	case 4:
		rpt, selem = 1, 3
	case 6:
		rpt, selem = 3, 1
	case 7:
		rpt, selem = 1, 1
	case 8:
		rpt, selem = 1, 2
	case 10:
		rpt, selem = 2, 1
	default:
		return c.undefined(insn)
	}
	if size == 3 && !q && selem != 1 {
		return c.undefined(insn)
	}
	esize := uint32(8) << size
	ebytes := uint64(esize / 8)
	datasize := 64
	if q {
		datasize = 128
	}
	elements := datasize / int(esize)
	addr, ok := c.base(rn)
	if !ok {
		return false
	}
	total := uint64(rpt * selem * datasize / 8)
	if l && !c.checkRead(addr, int(total)) || !l && !c.checkWrite(addr, int(total)) {
		return false
	}
	a := addr
	for r := 0; r < rpt; r++ {
		if l {
			// A load replaces the whole register, even with Q = 0.
			for s := 0; s < selem; s++ {
				c.V[(rt+uint32(r)+uint32(s))%32] = [2]uint64{}
			}
		}
		for e := 0; e < elements; e++ {
			t := (rt + uint32(r)) % 32
			for s := 0; s < selem; s++ {
				if l {
					v, _ := c.load(a, int(ebytes))
					c.setElem(t, e, esize, v)
				} else {
					c.store(a, int(ebytes), c.elem(t, e, esize))
				}
				a += ebytes
				t = (t + 1) % 32
			}
		}
	}
	if post {
		if rm == 31 {
			addr += total
		} else {
			addr += c.X[rm]
		}
		c.setXSP(rn, addr)
	}
	c.PC += 4
	return true
}

// AdvSIMD load/store single structure (lane, or LDnR replicate).
func (c *CPU) simdSingle(insn uint32) bool {
	q := insn>>30&1 != 0
	l := insn>>22&1 != 0
	post := insn>>23&1 != 0
	r := insn >> 21 & 1
	rm := insn >> 16 & 31
	opcode := insn >> 13 & 7
	s := insn >> 12 & 1
	size := insn >> 10 & 3
	rn := insn >> 5 & 31
	rt := insn & 31
	selem := int(opcode&1<<1|r) + 1
	scale := opcode >> 1
	replicate := false
	var index int
	switch scale {
	case 0:
		index = int(b2u(q)<<3 | s<<2 | size)
	case 1:
		if size&1 != 0 {
			return c.undefined(insn)
		}
		index = int(b2u(q)<<2 | s<<1 | size>>1)
	case 2:
		if size&2 != 0 {
			return c.undefined(insn)
		}
		if size&1 == 0 {
			index = int(b2u(q)<<1 | s)
		} else {
			if s != 0 {
				return c.undefined(insn)
			}
			index = int(b2u(q))
			scale = 3
		}
	case 3:
		if !l || s != 0 {
			return c.undefined(insn)
		}
		scale = size
		replicate = true
	}
	esize := uint32(8) << scale
	ebytes := uint64(esize / 8)
	addr, ok := c.base(rn)
	if !ok {
		return false
	}
	total := uint64(selem) * ebytes
	if l && !c.checkRead(addr, int(total)) || !l && !c.checkWrite(addr, int(total)) {
		return false
	}
	a := addr
	t := rt
	for i := 0; i < selem; i++ {
		if replicate {
			v, _ := c.load(a, int(ebytes))
			v = replicate64(v, esize)
			hi := v
			if !q {
				hi = 0
			}
			c.V[t] = [2]uint64{v, hi}
		} else if l {
			v, _ := c.load(a, int(ebytes))
			c.setElem(t, index, esize, v)
		} else {
			c.store(a, int(ebytes), c.elem(t, index, esize))
		}
		a += ebytes
		t = (t + 1) % 32
	}
	if post {
		if rm == 31 {
			addr += total
		} else {
			addr += c.X[rm]
		}
		c.setXSP(rn, addr)
	}
	c.PC += 4
	return true
}

func b2u(b bool) uint32 {
	if b {
		return 1
	}
	return 0
}

// replicate64 repeats an esize-bit value over 64 bits.
func replicate64(v uint64, esize uint32) uint64 { return replicate(v, esize) }

var (
	crcIEEE       = crc32.MakeTable(crc32.IEEE)
	crcCastagnoli = crc32.MakeTable(crc32.Castagnoli)
)

// crc32Update is CRC32{B,H,W,X} and CRC32C*: no inversion before or after.
func crc32Update(acc uint32, v uint64, size uint32, castagnoli bool) uint32 {
	var b [8]byte
	for i := uint32(0); i < size; i++ {
		b[i] = byte(v >> (8 * i))
	}
	tab := crcIEEE
	if castagnoli {
		tab = crcCastagnoli
	}
	return ^crc32.Update(^acc, tab, b[:size])
}
