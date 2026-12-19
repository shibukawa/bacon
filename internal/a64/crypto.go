package a64

import (
	"encoding/binary"
	"math/bits"
)

// The cryptographic instructions: AES, SHA-1, SHA-256 and the 64-bit
// polynomial multiplication. The tables are indexed with secrets, so the
// time they take tells more than the hardware's instructions do.

var (
	aesSbox, aesInvSbox [256]byte
	// aesMix and aesInvMix are the MixColumns products of a byte in row 0
	// of a column; the other rows' are rotations.
	aesMix, aesInvMix [256]uint32
)

// gmul multiplies in AES's GF(2^8).
func gmul(a, b byte) byte {
	var r byte
	for ; b != 0; b >>= 1 {
		if b&1 != 0 {
			r ^= a
		}
		a = a<<1 ^ a>>7*0x1B
	}
	return r
}

func init() {
	// The S-box: the inverse in GF(2^8), found by walking the powers of a
	// generator (3) and of its inverse (0xF6), and then an affine map.
	p, q := byte(1), byte(1)
	for {
		p = gmul(p, 3)
		q = gmul(q, 0xF6)
		aesSbox[p] = q ^ bits.RotateLeft8(q, 1) ^ bits.RotateLeft8(q, 2) ^
			bits.RotateLeft8(q, 3) ^ bits.RotateLeft8(q, 4) ^ 0x63
		if p == 1 {
			break
		}
	}
	aesSbox[0] = 0x63
	for i, s := range aesSbox {
		aesInvSbox[s] = byte(i)
	}
	column := func(b, r0, r1, r2, r3 byte) uint32 {
		return uint32(gmul(b, r0)) | uint32(gmul(b, r1))<<8 | uint32(gmul(b, r2))<<16 | uint32(gmul(b, r3))<<24
	}
	for i := range aesMix {
		aesMix[i] = column(byte(i), 2, 1, 1, 3)
		aesInvMix[i] = column(byte(i), 14, 9, 13, 11)
	}
}

func mixColumn(t *[256]uint32, w uint32) uint32 {
	return t[w&0xFF] ^ bits.RotateLeft32(t[w>>8&0xFF], 8) ^
		bits.RotateLeft32(t[w>>16&0xFF], 16) ^ bits.RotateLeft32(t[w>>24], 24)
}

func mixColumns(t *[256]uint32, v uint64) uint64 {
	return uint64(mixColumn(t, uint32(v))) | uint64(mixColumn(t, uint32(v>>32)))<<32
}

// cryptoAES executes AESE, AESD, AESMC and AESIMC.
func (c *CPU) cryptoAES(insn uint32) bool {
	if !c.Feat.Crypto {
		return c.undefined(insn)
	}
	rd := insn & 31
	n := c.V[insn>>5&31]
	switch insn >> 12 & 31 {
	case 4, 5: // AESE, AESD: add the key, ShiftRows, SubBytes
		d := c.V[rd]
		var in, out [16]byte
		binary.LittleEndian.PutUint64(in[:], n[0]^d[0])
		binary.LittleEndian.PutUint64(in[8:], n[1]^d[1])
		if insn>>12&1 == 0 {
			for i := range out {
				out[i] = aesSbox[in[(i+4*(i&3))&15]]
			}
		} else {
			for i := range out {
				out[i] = aesInvSbox[in[(i-4*(i&3))&15]]
			}
		}
		c.V[rd] = [2]uint64{binary.LittleEndian.Uint64(out[:]), binary.LittleEndian.Uint64(out[8:])}
	case 6: // AESMC
		c.V[rd] = [2]uint64{mixColumns(&aesMix, n[0]), mixColumns(&aesMix, n[1])}
	case 7: // AESIMC
		c.V[rd] = [2]uint64{mixColumns(&aesInvMix, n[0]), mixColumns(&aesInvMix, n[1])}
	default:
		return c.undefined(insn)
	}
	c.PC += 4
	return true
}

// clmulLow is the low half of the carry-less product of x and y. The sets
// of every fourth bit are multiplied as integers: the carries stay in the
// gaps between the bits of a product.
func clmulLow(x, y uint64) uint64 {
	const m0, m1, m2, m3 = 0x1111111111111111, 0x2222222222222222, 0x4444444444444444, 0x8888888888888888
	x0, x1, x2, x3 := x&m0, x&m1, x&m2, x&m3
	y0, y1, y2, y3 := y&m0, y&m1, y&m2, y&m3
	return (x0*y0^x1*y3^x2*y2^x3*y1)&m0 |
		(x0*y1^x1*y0^x2*y3^x3*y2)&m1 |
		(x0*y2^x1*y1^x2*y0^x3*y3)&m2 |
		(x0*y3^x1*y2^x2*y1^x3*y0)&m3
}

// clmul is the carry-less product of x and y (PMULL of 64 bits).
func clmul(x, y uint64) (lo, hi uint64) {
	// Reversing the bits of the factors reverses the product, which has
	// 127 bits: its low half is then the high one, but for one bit.
	return clmulLow(x, y), bits.Reverse64(clmulLow(bits.Reverse64(x), bits.Reverse64(y))) >> 1
}

func words(v [2]uint64) [4]uint32 {
	return [4]uint32{uint32(v[0]), uint32(v[0] >> 32), uint32(v[1]), uint32(v[1] >> 32)}
}

func fromWords(w [4]uint32) [2]uint64 {
	return [2]uint64{uint64(w[0]) | uint64(w[1])<<32, uint64(w[2]) | uint64(w[3])<<32}
}

// cryptoSHA3 executes the SHA instructions with three registers.
func (c *CPU) cryptoSHA3(insn uint32) bool {
	if !c.Feat.Crypto {
		return c.undefined(insn)
	}
	rd := insn & 31
	vd, vn, vm := c.V[rd], c.V[insn>>5&31], c.V[insn>>16&31]
	d, n, m := words(vd), words(vn), words(vm)
	switch op := insn >> 12 & 7; op {
	case 0, 1, 2: // SHA1C, SHA1P, SHA1M: four rounds
		a, b, x, y, e := d[0], d[1], d[2], d[3], n[0]
		for _, w := range m {
			var f uint32
			switch op {
			case 0:
				f = (x^y)&b ^ y
			case 1:
				f = b ^ x ^ y
			default:
				f = b&x | (b|x)&y
			}
			a, b, x, y, e = bits.RotateLeft32(a, 5)+f+e+w, a, bits.RotateLeft32(b, 30), x, y
		}
		c.V[rd] = fromWords([4]uint32{a, b, x, y})
	case 3: // SHA1SU0
		c.V[rd] = [2]uint64{vd[0] ^ vd[1] ^ vm[0], vd[1] ^ vn[0] ^ vm[1]}
	case 4, 5: // SHA256H, SHA256H2: four rounds; one gives a-d, the other e-h
		x, y := d, n
		if op == 5 {
			x, y = n, d
		}
		for _, w := range m {
			e, a := y[0], x[0]
			t1 := y[3] + w + ((y[1]^y[2])&e ^ y[2]) +
				(bits.RotateLeft32(e, -6) ^ bits.RotateLeft32(e, -11) ^ bits.RotateLeft32(e, -25))
			t2 := (bits.RotateLeft32(a, -2) ^ bits.RotateLeft32(a, -13) ^ bits.RotateLeft32(a, -22)) +
				(a&x[1] | (a|x[1])&x[2])
			y = [4]uint32{x[3] + t1, y[0], y[1], y[2]}
			x = [4]uint32{t1 + t2, x[0], x[1], x[2]}
		}
		if op == 5 {
			x = y
		}
		c.V[rd] = fromWords(x)
	case 6: // SHA256SU1
		s1 := func(x uint32) uint32 {
			return bits.RotateLeft32(x, -17) ^ bits.RotateLeft32(x, -19) ^ x>>10
		}
		var r [4]uint32
		r[0] = d[0] + n[1] + s1(m[2])
		r[1] = d[1] + n[2] + s1(m[3])
		r[2] = d[2] + n[3] + s1(r[0])
		r[3] = d[3] + m[0] + s1(r[1])
		c.V[rd] = fromWords(r)
	default:
		return c.undefined(insn)
	}
	c.PC += 4
	return true
}

// cryptoSHA2 executes the SHA instructions with two registers.
func (c *CPU) cryptoSHA2(insn uint32) bool {
	if !c.Feat.Crypto {
		return c.undefined(insn)
	}
	rd := insn & 31
	d, n := words(c.V[rd]), words(c.V[insn>>5&31])
	switch insn >> 12 & 31 {
	case 0: // SHA1H
		c.setV(rd, uint64(bits.RotateLeft32(n[0], 30)))
	case 1: // SHA1SU1
		t0 := d[0] ^ n[1]
		c.V[rd] = fromWords([4]uint32{
			bits.RotateLeft32(t0, 1),
			bits.RotateLeft32(d[1]^n[2], 1),
			bits.RotateLeft32(d[2]^n[3], 1),
			bits.RotateLeft32(d[3], 1) ^ bits.RotateLeft32(t0, 2),
		})
	case 2: // SHA256SU0
		s0 := func(x uint32) uint32 {
			return bits.RotateLeft32(x, -7) ^ bits.RotateLeft32(x, -18) ^ x>>3
		}
		c.V[rd] = fromWords([4]uint32{d[0] + s0(d[1]), d[1] + s0(d[2]), d[2] + s0(d[3]), d[3] + s0(n[0])})
	default:
		return c.undefined(insn)
	}
	c.PC += 4
	return true
}

// threeSameExtra executes SQRDMLAH, SQRDMLSH, SDOT and UDOT.
func (c *CPU) threeSameExtra(insn uint32, scalar bool) bool {
	q := insn>>30&1 != 0
	u := insn>>29&1 != 0
	size := insn >> 22 & 3
	rm := insn >> 16 & 31
	rn := insn >> 5 & 31
	rd := insn & 31
	switch op := insn >> 11 & 15; {
	case u && op < 2 && c.Feat.RDM && (size == 1 || size == 2):
		esize, n := geometry(q, size)
		if scalar {
			n = 1
		}
		a, b, d := c.get(rn, esize, n), c.get(rm, esize, n), c.get(rd, esize, n)
		var r lanes
		for i := 0; i < n; i++ {
			r[i] = c.sqrdmla(d[i], a[i], b[i], esize, op == 1)
		}
		c.put(rd, esize, n, &r)
	case op == 2 && !scalar && c.Feat.DotProd && size == 2:
		c.dot(rd, rn, words(c.V[rm]), q, u)
	default:
		return c.undefined(insn)
	}
	c.PC += 4
	return true
}

// sqrdmla is d + 2*x*y/2^esize (or, sub, minus), rounded and saturated
// once.
func (c *CPU) sqrdmla(d, x, y uint64, esize uint32, sub bool) uint64 {
	// All of it halved, to fit in 64 bits.
	p := sx(x, esize) * sx(y, esize)
	if sub {
		p = -p
	}
	s := sx(d, esize)<<(esize-1) + p + 1<<(esize-2)
	return c.satS(s>>(esize-1), esize)
}

// dot adds to each word of rd the dot product of the four bytes there of
// rn and of m.
func (c *CPU) dot(rd, rn uint32, m [4]uint32, q, unsigned bool) {
	n, d := words(c.V[rn]), words(c.V[rd])
	var r [4]uint32
	for i := range r {
		if i >= 2 && !q {
			break
		}
		s := d[i]
		for b := 0; b < 32; b += 8 {
			if unsigned {
				s += uint32(uint8(n[i]>>b)) * uint32(uint8(m[i]>>b))
			} else {
				s += uint32(int32(int8(n[i]>>b)) * int32(int8(m[i]>>b)))
			}
		}
		r[i] = s
	}
	c.V[rd] = fromWords(r)
}
