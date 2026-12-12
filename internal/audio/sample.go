package audio

import (
	"encoding/binary"
	"math"
)

// Encoding is the representation of one sample in memory.
type Encoding int

const (
	U8 Encoding = iota
	S8
	S16LE
	S16BE
	S24LE // packed in 3 bytes
	S24BE
	S24In32LE // low 3 bytes of 4
	S24In32BE
	S32LE
	S32BE
	F32LE
	F32BE
	ALaw
	MuLaw
)

// Size is the number of bytes per sample.
func (e Encoding) Size() int {
	switch e {
	case U8, S8, ALaw, MuLaw:
		return 1
	case S16LE, S16BE:
		return 2
	case S24LE, S24BE:
		return 3
	}
	return 4
}

// Silence fills p with silent samples.
func (e Encoding) Silence(p []byte) {
	var b byte
	switch e {
	case U8:
		b = 0x80
	case ALaw:
		b = 0xd5
	case MuLaw:
		b = 0xff
	}
	for i := range p {
		p[i] = b
	}
}

// Decode converts samples to float32 until dst or src is exhausted.
func (e Encoding) Decode(dst []float32, src []byte) {
	le, be := binary.LittleEndian, binary.BigEndian
	sz := e.Size()
	n := min(len(dst), len(src)/sz)
	for i := 0; i < n; i++ {
		b := src[i*sz : i*sz+sz]
		var v float32
		switch e {
		case U8:
			v = float32(int(b[0])-128) / (1 << 7)
		case S8:
			v = float32(int8(b[0])) / (1 << 7)
		case S16LE:
			v = float32(int16(le.Uint16(b))) / (1 << 15)
		case S16BE:
			v = float32(int16(be.Uint16(b))) / (1 << 15)
		case S24LE:
			v = float32(int32(uint32(b[0])<<8|uint32(b[1])<<16|uint32(b[2])<<24)) / (1 << 31)
		case S24BE:
			v = float32(int32(uint32(b[2])<<8|uint32(b[1])<<16|uint32(b[0])<<24)) / (1 << 31)
		case S24In32LE:
			v = float32(int32(le.Uint32(b)<<8)) / (1 << 31)
		case S24In32BE:
			v = float32(int32(be.Uint32(b)<<8)) / (1 << 31)
		case S32LE:
			v = float32(int32(le.Uint32(b))) / (1 << 31)
		case S32BE:
			v = float32(int32(be.Uint32(b))) / (1 << 31)
		case F32LE:
			v = math.Float32frombits(le.Uint32(b))
		case F32BE:
			v = math.Float32frombits(be.Uint32(b))
		case ALaw:
			v = float32(alawDecode(b[0])) / (1 << 15)
		case MuLaw:
			v = float32(mulawDecode(b[0])) / (1 << 15)
		}
		dst[i] = v
	}
}

// Encode converts float32 samples until dst or src is exhausted.
func (e Encoding) Encode(dst []byte, src []float32) {
	le, be := binary.LittleEndian, binary.BigEndian
	sz := e.Size()
	n := min(len(src), len(dst)/sz)
	for i := 0; i < n; i++ {
		b := dst[i*sz : i*sz+sz]
		v := src[i]
		switch e {
		case U8:
			b[0] = byte(quantize(v, 8) + 128)
		case S8:
			b[0] = byte(quantize(v, 8))
		case S16LE:
			le.PutUint16(b, uint16(quantize(v, 16)))
		case S16BE:
			be.PutUint16(b, uint16(quantize(v, 16)))
		case S24LE:
			q := quantize(v, 24)
			b[0], b[1], b[2] = byte(q), byte(q>>8), byte(q>>16)
		case S24BE:
			q := quantize(v, 24)
			b[2], b[1], b[0] = byte(q), byte(q>>8), byte(q>>16)
		case S24In32LE:
			le.PutUint32(b, uint32(quantize(v, 24)))
		case S24In32BE:
			be.PutUint32(b, uint32(quantize(v, 24)))
		case S32LE:
			le.PutUint32(b, uint32(quantize(v, 32)))
		case S32BE:
			be.PutUint32(b, uint32(quantize(v, 32)))
		case F32LE:
			le.PutUint32(b, math.Float32bits(v))
		case F32BE:
			be.PutUint32(b, math.Float32bits(v))
		case ALaw:
			b[0] = alawEncode(int(quantize(v, 16)))
		case MuLaw:
			b[0] = mulawEncode(int(quantize(v, 16)))
		}
	}
}

// quantize scales v to a signed integer of the given width, clipping.
func quantize(v float32, bits uint) int64 {
	full := float64(int64(1) << (bits - 1))
	x := math.RoundToEven(float64(v) * full)
	switch {
	case x != x:
		return 0
	case x >= full:
		return int64(full) - 1
	case x < -full:
		return -int64(full)
	}
	return int64(x)
}

// G.711.

func mulawDecode(b byte) int {
	b = ^b
	v := (int(b&0xf)<<3+0x84)<<(b>>4&7) - 0x84
	if b&0x80 != 0 {
		return -v
	}
	return v
}

func mulawEncode(v int) byte {
	var sign byte
	if v < 0 {
		v, sign = -v, 0x80
	}
	v = min(v, 32635) + 0x84
	exp := 7
	for m := 0x4000; exp > 0 && v&m == 0; m >>= 1 {
		exp--
	}
	return ^(sign | byte(exp)<<4 | byte(v>>(exp+3)&0xf))
}

func alawDecode(b byte) int {
	b ^= 0x55
	v := int(b&0xf)<<4 + 8
	if exp := b >> 4 & 7; exp > 0 {
		v = (v + 0x100) << (exp - 1)
	}
	if b&0x80 == 0 {
		return -v
	}
	return v
}

func alawEncode(v int) byte {
	sign := byte(0x80)
	if v < 0 {
		v, sign = -v-1, 0
	}
	v = min(v, 32767)
	var b byte
	if v < 256 {
		b = byte(v >> 4)
	} else {
		exp := 7
		for m := 0x4000; exp > 1 && v&m == 0; m >>= 1 {
			exp--
		}
		b = byte(exp)<<4 | byte(v>>(exp+3)&0xf)
	}
	return (b | sign) ^ 0x55
}
