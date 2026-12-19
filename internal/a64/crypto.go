package a64

import "math/bits"

// The cryptographic extensions: AES (FEAT_AES, with FEAT_PMULL in
// threeDiff), SHA1, SHA256 (FEAT_SHA1, FEAT_SHA256), SHA512 and SHA3
// (FEAT_SHA512, FEAT_SHA3). Vectors are taken as two 64-bit halves.

// crypto executes an instruction of the cryptographic groups, if insn is
// one: ok is false for the others.
func (c *CPU) crypto(insn uint32) (done, ok bool) {
	rd, rn, rm := insn&31, insn>>5&31, insn>>16&31
	switch {
	case insn&0xFF3E0C00 == 0x4E280800: // AES
		if !c.Feat.AES {
			return c.undefined(insn), true
		}
		x := c.V[rn]
		switch insn >> 12 & 31 {
		case 4: // AESE
			c.V[rd] = aesSubShift(xor128(c.V[rd], x), &aesSbox, &aesShift)
		case 5: // AESD
			c.V[rd] = aesSubShift(xor128(c.V[rd], x), &aesInvSbox, &aesInvShift)
		case 6: // AESMC
			c.V[rd] = aesMix(x, false)
		case 7: // AESIMC
			c.V[rd] = aesMix(x, true)
		default:
			return c.undefined(insn), true
		}
	case insn&0xFF208C00 == 0x5E000000: // SHA three register
		op := insn >> 12 & 7
		if op == 7 || op < 4 && !c.Feat.SHA1 || op >= 4 && !c.Feat.SHA2 {
			return c.undefined(insn), true
		}
		d, n, m := c.V[rd], c.V[rn], c.V[rm]
		switch op {
		case 0, 1, 2: // SHA1C, SHA1P, SHA1M
			c.V[rd] = sha1Hash(d, uint32(n[0]), m, op)
		case 3: // SHA1SU0
			c.V[rd] = [2]uint64{d[1] ^ d[0] ^ m[0], n[0] ^ d[1] ^ m[1]}
		case 4: // SHA256H
			c.V[rd], _ = sha256Hash(d, n, m)
		case 5: // SHA256H2
			_, c.V[rd] = sha256Hash(n, d, m)
		case 6: // SHA256SU1
			c.V[rd] = sha256SU1(d, n, m)
		}
	case insn&0xFF3E0C00 == 0x5E280800: // SHA two register
		op := insn >> 12 & 31
		if op > 2 || op < 2 && !c.Feat.SHA1 || op == 2 && !c.Feat.SHA2 {
			return c.undefined(insn), true
		}
		d, n := c.V[rd], c.V[rn]
		switch op {
		case 0: // SHA1H
			c.V[rd] = [2]uint64{uint64(bits.RotateLeft32(uint32(n[0]), 30)), 0}
		case 1: // SHA1SU1
			t := xor128(d, [2]uint64{n[0]>>32 | n[1]<<32, n[1] >> 32})
			w := [4]uint32{uint32(t[0]), uint32(t[0] >> 32), uint32(t[1]), uint32(t[1] >> 32)}
			r0 := bits.RotateLeft32(w[0], 1)
			r1 := bits.RotateLeft32(w[1], 1)
			r2 := bits.RotateLeft32(w[2], 1)
			r3 := bits.RotateLeft32(w[3], 1) ^ bits.RotateLeft32(w[0], 2)
			c.V[rd] = [2]uint64{uint64(r0) | uint64(r1)<<32, uint64(r2) | uint64(r3)<<32}
		case 2: // SHA256SU0
			w := words(d)
			t := [4]uint32{w[1], w[2], w[3], uint32(n[0])}
			var r [4]uint32
			for e := range r {
				x := t[e]
				r[e] = (bits.RotateLeft32(x, -7) ^ bits.RotateLeft32(x, -18) ^ x>>3) + w[e]
			}
			c.V[rd] = unwords(r)
		}
	case insn&0xFFE0B000 == 0xCE608000: // SHA512H, SHA512H2, SHA512SU1, RAX1
		op := insn >> 10 & 3
		if insn>>14&1 != 0 || op < 3 && !c.Feat.SHA512 || op == 3 && !c.Feat.SHA3 {
			return c.undefined(insn), true
		}
		w, x, y := c.V[rd], c.V[rn], c.V[rm]
		switch op {
		case 0:
			c.V[rd] = sha512H(w, x, y)
		case 1:
			c.V[rd] = sha512H2(w, x, y)
		case 2:
			s1 := func(v uint64) uint64 { return bits.RotateLeft64(v, -19) ^ bits.RotateLeft64(v, -61) ^ v>>6 }
			c.V[rd] = [2]uint64{w[0] + s1(x[0]) + y[0], w[1] + s1(x[1]) + y[1]}
		case 3:
			c.V[rd] = [2]uint64{x[0] ^ bits.RotateLeft64(y[0], 1), x[1] ^ bits.RotateLeft64(y[1], 1)}
		}
	case insn&0xFFFFFC00 == 0xCEC08000: // SHA512SU0
		if !c.Feat.SHA512 {
			return c.undefined(insn), true
		}
		w, x := c.V[rd], c.V[rn]
		s0 := func(v uint64) uint64 { return bits.RotateLeft64(v, -1) ^ bits.RotateLeft64(v, -8) ^ v>>7 }
		c.V[rd] = [2]uint64{w[0] + s0(w[1]), w[1] + s0(x[0])}
	case insn&0xFFC08000 == 0xCE000000: // EOR3, BCAX
		if !c.Feat.SHA3 {
			return c.undefined(insn), true
		}
		n, m, a := c.V[rn], c.V[rm], c.V[insn>>10&31]
		if insn>>21&1 == 0 {
			c.V[rd] = [2]uint64{n[0] ^ m[0] ^ a[0], n[1] ^ m[1] ^ a[1]}
		} else {
			c.V[rd] = [2]uint64{n[0] ^ m[0]&^a[0], n[1] ^ m[1]&^a[1]}
		}
	case insn&0xFFE00000 == 0xCE800000: // XAR
		if !c.Feat.SHA3 {
			return c.undefined(insn), true
		}
		sh := -int(insn >> 10 & 63)
		n, m := c.V[rn], c.V[rm]
		c.V[rd] = [2]uint64{bits.RotateLeft64(n[0]^m[0], sh), bits.RotateLeft64(n[1]^m[1], sh)}
	default:
		return false, false
	}
	c.PC += 4
	return true, true
}

func xor128(a, b [2]uint64) [2]uint64 { return [2]uint64{a[0] ^ b[0], a[1] ^ b[1]} }

func words(v [2]uint64) [4]uint32 {
	return [4]uint32{uint32(v[0]), uint32(v[0] >> 32), uint32(v[1]), uint32(v[1] >> 32)}
}

func unwords(w [4]uint32) [2]uint64 {
	return [2]uint64{uint64(w[0]) | uint64(w[1])<<32, uint64(w[2]) | uint64(w[3])<<32}
}

func bytes16(v [2]uint64) (b [16]byte) {
	for i := range b {
		b[i] = byte(v[i/8] >> (8 * (i % 8)))
	}
	return b
}

func unbytes16(b [16]byte) (v [2]uint64) {
	for i, x := range b {
		v[i/8] |= uint64(x) << (8 * (i % 8))
	}
	return v
}

// The AES state is column-major: byte i is row i%4, column i/4.
var (
	aesShift    = [16]byte{0, 5, 10, 15, 4, 9, 14, 3, 8, 13, 2, 7, 12, 1, 6, 11}
	aesInvShift = [16]byte{0, 13, 10, 7, 4, 1, 14, 11, 8, 5, 2, 15, 12, 9, 6, 3}

	aesSbox, aesInvSbox [256]byte
)

func init() {
	// The S-box is the inverse in GF(2^8) followed by an affine map.
	for i := 0; i < 256; i++ {
		inv := byte(0)
		if i != 0 {
			for j := 1; j < 256; j++ {
				if gfMul(byte(i), byte(j)) == 1 {
					inv = byte(j)
					break
				}
			}
		}
		s := inv ^ bits.RotateLeft8(inv, 1) ^ bits.RotateLeft8(inv, 2) ^
			bits.RotateLeft8(inv, 3) ^ bits.RotateLeft8(inv, 4) ^ 0x63
		aesSbox[i] = s
		aesInvSbox[s] = byte(i)
	}
}

// gfMul multiplies in GF(2^8) modulo x^8 + x^4 + x^3 + x + 1.
func gfMul(a, b byte) byte {
	var p byte
	for b != 0 {
		if b&1 != 0 {
			p ^= a
		}
		a = a<<1 ^ 0x1B*(a>>7)
		b >>= 1
	}
	return p
}

// aesSubShift is (Inv)ShiftRows then (Inv)SubBytes.
func aesSubShift(v [2]uint64, box *[256]byte, shift *[16]byte) [2]uint64 {
	in := bytes16(v)
	var out [16]byte
	for i := range out {
		out[i] = box[in[shift[i]]]
	}
	return unbytes16(out)
}

// aesMix is MixColumns, or InvMixColumns.
func aesMix(v [2]uint64, inv bool) [2]uint64 {
	in := bytes16(v)
	var out [16]byte
	m := [4]byte{2, 3, 1, 1}
	if inv {
		m = [4]byte{14, 11, 13, 9}
	}
	for col := 0; col < 4; col++ {
		a := in[4*col : 4*col+4]
		for r := 0; r < 4; r++ {
			out[4*col+r] = gfMul(a[r], m[0]) ^ gfMul(a[(r+1)%4], m[1]) ^
				gfMul(a[(r+2)%4], m[2]) ^ gfMul(a[(r+3)%4], m[3])
		}
	}
	return unbytes16(out)
}

// sha1Hash is SHA1C (op 0, choose), SHA1P (1, parity), SHA1M (2,
// majority): four rounds on the state x:y with the schedule words w.
func sha1Hash(xv [2]uint64, y uint32, wv [2]uint64, op uint32) [2]uint64 {
	x, w := words(xv), words(wv)
	for e := 0; e < 4; e++ {
		var t uint32
		switch op {
		case 0:
			t = (x[2]^x[3])&x[1] ^ x[3]
		case 1:
			t = x[1] ^ x[2] ^ x[3]
		default:
			t = x[1]&x[2] | (x[1]|x[2])&x[3]
		}
		y += bits.RotateLeft32(x[0], 5) + t + w[e]
		x[1] = bits.RotateLeft32(x[1], 30)
		// <Y, X> = ROL(Y:X, 32)
		y, x = x[3], [4]uint32{y, x[0], x[1], x[2]}
	}
	return unwords(x)
}

// sha256Hash is SHA256hash: SHA256H returns x, SHA256H2 y.
func sha256Hash(xv, yv, wv [2]uint64) (xr, yr [2]uint64) {
	x, y, w := words(xv), words(yv), words(wv)
	for e := 0; e < 4; e++ {
		chs := (y[1]^y[2])&y[0] ^ y[2]
		maj := x[0]&x[1] | (x[0]|x[1])&x[2]
		s1 := bits.RotateLeft32(y[0], -6) ^ bits.RotateLeft32(y[0], -11) ^ bits.RotateLeft32(y[0], -25)
		s0 := bits.RotateLeft32(x[0], -2) ^ bits.RotateLeft32(x[0], -13) ^ bits.RotateLeft32(x[0], -22)
		t := y[3] + s1 + chs + w[e]
		x[3] += t
		y[3] = t + s0 + maj
		// <Y, X> = ROL(Y:X, 32)
		x, y = [4]uint32{y[3], x[0], x[1], x[2]}, [4]uint32{x[3], y[0], y[1], y[2]}
	}
	return unwords(x), unwords(y)
}

func sha256SU1(dv, nv, mv [2]uint64) [2]uint64 {
	d, n, m := words(dv), words(nv), words(mv)
	t0 := [4]uint32{n[1], n[2], n[3], m[0]}
	s1 := func(x uint32) uint32 { return bits.RotateLeft32(x, -17) ^ bits.RotateLeft32(x, -19) ^ x>>10 }
	var r [4]uint32
	r[0] = s1(m[2]) + d[0] + t0[0]
	r[1] = s1(m[3]) + d[1] + t0[1]
	r[2] = s1(r[0]) + d[2] + t0[2]
	r[3] = s1(r[1]) + d[3] + t0[3]
	return unwords(r)
}

func sha512H(w, x, y [2]uint64) [2]uint64 {
	sig1 := func(v uint64) uint64 {
		return bits.RotateLeft64(v, -14) ^ bits.RotateLeft64(v, -18) ^ bits.RotateLeft64(v, -41)
	}
	hi := y[1]&x[0] ^ ^y[1]&x[1]
	hi += sig1(y[1]) + w[1]
	tmp := hi + y[0]
	lo := tmp&y[1] ^ ^tmp&x[0]
	lo += sig1(tmp) + w[0]
	return [2]uint64{lo, hi}
}

func sha512H2(w, x, y [2]uint64) [2]uint64 {
	sig0 := func(v uint64) uint64 {
		return bits.RotateLeft64(v, -28) ^ bits.RotateLeft64(v, -34) ^ bits.RotateLeft64(v, -39)
	}
	hi := x[0]&y[1] ^ x[0]&y[0] ^ y[1]&y[0]
	hi += sig0(y[0]) + w[1]
	lo := hi&y[0] ^ hi&y[1] ^ y[1]&y[0]
	lo += sig0(hi) + w[0]
	return [2]uint64{lo, hi}
}

// clmul64 is the carry-less product of two 64-bit polynomials.
func clmul64(x, y uint64) (lo, hi uint64) {
	for i := uint(0); i < 64; i++ {
		if y>>i&1 != 0 {
			lo ^= x << i
			if i != 0 {
				hi ^= x >> (64 - i)
			}
		}
	}
	return lo, hi
}
