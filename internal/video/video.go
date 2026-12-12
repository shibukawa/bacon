// Package video holds what the emulated V4L2 codec device needs to know about
// the host's codecs and their streams.
package video

import (
	"context"
	"encoding/binary"
	"sync"

	"github.com/shibukawa/hwmediacodec"
)

// hardware asks the drivers once.
var hardware = sync.OnceValue(func() map[hwmediacodec.Direction][]hwmediacodec.Codec {
	found := map[hwmediacodec.Direction][]hwmediacodec.Codec{}
	caps, _ := hwmediacodec.Probe(context.Background()) // with an error, what was found before it
	for _, dir := range []hwmediacodec.Direction{hwmediacodec.Decode, hwmediacodec.Encode} {
		for _, c := range []hwmediacodec.Codec{hwmediacodec.H264, hwmediacodec.HEVC} {
			for _, have := range caps {
				if have.Codec == c && have.Direction == dir && have.Hardware {
					found[dir] = append(found[dir], c)
					break
				}
			}
		}
	}
	return found
})

// Hardware returns the codecs the host handles in hardware. The first call takes
// a moment.
func Hardware(dir hwmediacodec.Direction) []hwmediacodec.Codec { return hardware()[dir] }

// NV12ToI420 rewrites the chroma of a tightly packed NV12 picture of the
// given (even) size as two planes. src and dst must not overlap.
func NV12ToI420(dst, src []byte, w, h int) {
	y := w * h
	copy(dst[:y], src[:y])
	c := y / 4
	u, v, uv := dst[y:y+c], dst[y+c:y+2*c], src[y:y+2*c]
	for i := range u {
		u[i], v[i] = uv[2*i], uv[2*i+1]
	}
}

// I420ToNV12 is the inverse of NV12ToI420.
func I420ToNV12(dst, src []byte, w, h int) {
	y := w * h
	copy(dst[:y], src[:y])
	c := y / 4
	u, v, uv := src[y:y+c], src[y+c:y+2*c], dst[y:y+2*c]
	for i := range u {
		uv[2*i], uv[2*i+1] = u[i], v[i]
	}
}

// PackNV12 copies the planes of f into a tightly packed picture.
func PackNV12(dst []byte, f *hwmediacodec.Frame) {
	for p, rows := range []int{f.Height, f.Height / 2} {
		for r := 0; r < rows; r++ {
			copy(dst[:f.Width], f.Planes[p][r*f.Strides[p]:])
			dst = dst[f.Width:]
		}
	}
}

// StreamSize returns the picture size that the first sequence parameter set
// in an Annex B access unit gives, if there is one.
func StreamSize(c hwmediacodec.Codec, au []byte) (w, h int, ok bool) {
	for i := 0; i+4 < len(au); i++ {
		if au[i] != 0 || au[i+1] != 0 || au[i+2] != 1 {
			continue
		}
		nal := au[i+3:]
		for j := 1; j+2 < len(nal); j++ {
			if nal[j] == 0 && nal[j+1] == 0 && nal[j+2] <= 1 {
				nal = nal[:j]
				break
			}
		}
		switch {
		case c == hwmediacodec.H264 && nal[0]&0x1f == 7:
			return h264Size(nal[1:])
		case c == hwmediacodec.H264 && nal[0]&0x1f <= 5, c == hwmediacodec.HEVC && nal[0]>>1&0x3f < 32:
			return 0, 0, false // picture data: no parameter sets after this
		case c == hwmediacodec.HEVC && nal[0]>>1&0x3f == 33 && len(nal) > 2:
			return hevcSize(nal[2:])
		}
		i += 2 + len(nal)
	}
	return 0, 0, false
}

// bitReader reads an RBSP. Reading past the end gives zeros and sets over.
type bitReader struct {
	b    []byte
	pos  int
	over bool
}

func newBitReader(nal []byte) *bitReader {
	b := make([]byte, 0, len(nal))
	for i, v := range nal {
		if i >= 2 && v == 3 && nal[i-1] == 0 && nal[i-2] == 0 {
			continue // emulation prevention
		}
		b = append(b, v)
	}
	return &bitReader{b: b}
}

func (r *bitReader) bits(n int) (v uint32) {
	for ; n > 0; n-- {
		v <<= 1
		if r.pos>>3 >= len(r.b) {
			r.over = true
		} else {
			v |= uint32(r.b[r.pos>>3]>>(7-r.pos&7)) & 1
		}
		r.pos++
	}
	return v
}

func (r *bitReader) skip(n int) {
	r.pos += n
	if r.pos > 8*len(r.b) {
		r.over = true
	}
}

func (r *bitReader) ue() uint32 {
	n := 0
	for r.bits(1) == 0 {
		if n++; n > 31 || r.over {
			r.over = true
			return 0
		}
	}
	return 1<<n - 1 + r.bits(n)
}

func (r *bitReader) se() int {
	v := int(r.ue())
	if v&1 != 0 {
		return (v + 1) / 2
	}
	return -v / 2
}

// size checks a result: coded size less cropping.
func (r *bitReader) size(w, h uint32, crop [4]uint32, unitX, unitY uint32) (int, int, bool) {
	cw, ch := uint64(crop[0]+crop[1])*uint64(unitX), uint64(crop[2]+crop[3])*uint64(unitY)
	if r.over || w > 16384 || h > 16384 || cw >= uint64(w) || ch >= uint64(h) {
		return 0, 0, false
	}
	return int(w) - int(cw), int(h) - int(ch), true
}

func (r *bitReader) crop() (c [4]uint32) {
	if r.bits(1) != 0 {
		for i := range c {
			c[i] = r.ue() & 0xffff
		}
	}
	return c
}

func h264Size(sps []byte) (int, int, bool) {
	if len(sps) < 4 {
		return 0, 0, false
	}
	profile := sps[0]
	r := newBitReader(sps[3:])
	r.ue() // id
	chroma := uint32(1)
	switch profile {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		if chroma = r.ue(); chroma == 3 {
			r.skip(1)
		}
		r.ue()
		r.ue()
		r.skip(1)
		if r.bits(1) != 0 { // scaling matrices
			lists := 8
			if chroma == 3 {
				lists = 12
			}
			for i := 0; i < lists; i++ {
				if r.bits(1) == 0 {
					continue
				}
				n := 16
				if i >= 6 {
					n = 64
				}
				last, next := 8, 8
				for j := 0; j < n; j++ {
					if next != 0 {
						next = (last + r.se()) & 0xff
					}
					if next != 0 {
						last = next
					}
				}
			}
		}
	}
	r.ue() // frame number size
	switch r.ue() {
	case 0:
		r.ue()
	case 1:
		r.skip(1)
		r.se()
		r.se()
		for n := r.ue(); n > 0 && !r.over; n-- {
			r.se()
		}
	}
	r.ue() // reference frames
	r.skip(1)
	w, h := (r.ue()+1)*16, (r.ue()+1)*16
	fieldUnits := uint32(1)
	if r.bits(1) == 0 { // fields
		fieldUnits = 2
		r.skip(1)
	}
	r.skip(1)
	unitX, unitY := uint32(2), 2*fieldUnits
	switch chroma {
	case 0, 3:
		unitX, unitY = 1, fieldUnits
	case 2:
		unitY = fieldUnits
	}
	return r.size(w, h*fieldUnits, r.crop(), unitX, unitY)
}

func hevcSize(sps []byte) (int, int, bool) {
	r := newBitReader(sps)
	r.skip(4)
	sub := int(r.bits(3)) // temporal sub-layers less one
	r.skip(1)
	r.skip(96) // general profile, tier and level
	flags := r.bits(16)
	if sub == 0 {
		r.pos -= 16
	}
	for i := 0; i < sub; i++ {
		if flags>>(15-2*i)&1 != 0 {
			r.skip(88)
		}
		if flags>>(14-2*i)&1 != 0 {
			r.skip(8)
		}
	}
	r.ue() // id
	chroma := r.ue()
	if chroma == 3 {
		r.skip(1)
	}
	w, h := r.ue(), r.ue()
	unitX, unitY := uint32(2), uint32(2)
	switch chroma {
	case 0, 3:
		unitX, unitY = 1, 1
	case 2:
		unitY = 1
	}
	return r.size(w, h, r.crop(), unitX, unitY)
}

// FourCC returns the V4L2 pixel format of a codec.
func FourCC(c hwmediacodec.Codec) uint32 {
	switch c {
	case hwmediacodec.H264:
		return binary.LittleEndian.Uint32([]byte("H264"))
	case hwmediacodec.HEVC:
		return binary.LittleEndian.Uint32([]byte("HEVC"))
	}
	return 0
}
