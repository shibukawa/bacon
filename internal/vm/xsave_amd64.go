package vm

import "encoding/binary"

// The guest has AVX but no larger vector state: XCR0 enables x87, SSE and
// the upper halves of the YMM registers, which is what Regs holds. CPUID
// must agree (AVX-512 and AMX are hidden), because many programs look only
// at the feature bits and not at XCR0.
const (
	xcr0AVX = 1<<0 | 1<<1 | 1<<2

	// XsaveSize is the size of an XSAVE image: the 512-byte FXSAVE area, the
	// header and the YMM upper halves. That offset is the same in the
	// standard and the compacted format, as no other component comes first.
	XsaveSize  = xsaveYMM + 16*16
	FxsaveSize = 512
	xsaveYMM   = 576

	xstateBV = 512 // offsets in the header
	xcompBV  = 520

	xcompCompacted = 1 << 63
)

// PutFxsave writes the x87 and SSE state as an FXSAVE image.
func (r *Regs) PutFxsave(b []byte) {
	le := binary.LittleEndian
	le.PutUint16(b[0:], uint16(r.FpCS[0]))     // FCW
	le.PutUint16(b[2:], uint16(r.FpCS[0]>>16)) // FSW
	b[4] = byte(r.FpCS[0] >> 32)               // abridged FTW
	b[5] = 0
	le.PutUint16(b[6:], uint16(r.FpCS[0]>>48))   // FOP
	le.PutUint64(b[8:], r.FpCS[1])               // FIP
	le.PutUint64(b[16:], r.XmmCS[0])             // FDP
	le.PutUint32(b[24:], uint32(r.XmmCS[1]))     // MXCSR
	le.PutUint32(b[28:], uint32(r.XmmCS[1]>>32)) // MXCSR_MASK
	for i, x := range r.ST {
		put128(b[32+16*i:], x)
	}
	for i, x := range r.XMM {
		put128(b[160+16*i:], x)
	}
}

// GetFxsave reads the x87 and SSE state from an FXSAVE image.
func (r *Regs) GetFxsave(b []byte) {
	r.getX87(b)
	for i := range r.XMM {
		r.XMM[i] = get128(b[160+16*i:])
	}
	r.getMXCSR(b)
}

func (r *Regs) getX87(b []byte) {
	le := binary.LittleEndian
	r.FpCS[0] = uint64(le.Uint16(b[0:])) | uint64(le.Uint16(b[2:]))<<16 | uint64(b[4])<<32 | uint64(le.Uint16(b[6:]))<<48
	r.FpCS[1] = le.Uint64(b[8:])
	r.XmmCS[0] = le.Uint64(b[16:])
	for i := range r.ST {
		r.ST[i] = get128(b[32+16*i:])
	}
}

// getMXCSR drops the bits that not every CPU has: loading them faults.
func (r *Regs) getMXCSR(b []byte) {
	r.XmmCS[1] = uint64(binary.LittleEndian.Uint32(b[24:])&mxcsrMask) | mxcsrMask<<32
}

// PutXsave writes the x87, SSE and AVX state as an XSAVE image in the
// standard format.
func (r *Regs) PutXsave(b []byte) {
	r.PutFxsave(b)
	clear(b[416:xsaveYMM]) // reserved, and the header
	bv := uint64(xcr0AVX)
	if r.YMMH == ([16][2]uint64{}) {
		// In its initial state: marking it as used would make the guest's
		// SSE code slow on some CPUs.
		bv &^= 1 << 2
	}
	binary.LittleEndian.PutUint64(b[xstateBV:], bv)
	for i, x := range r.YMMH {
		put128(b[xsaveYMM+16*i:], x)
	}
}

// GetXsave reads an XSAVE image in either format. Components that the header
// does not list are in their initial state, whatever the image contains.
func (r *Regs) GetXsave(b []byte) {
	bv := binary.LittleEndian.Uint64(b[xstateBV:])
	if bv&(1<<0) != 0 {
		r.getX87(b)
	} else {
		r.FpCS, r.ST, r.XmmCS[0] = [2]uint64{fcwDefault}, [8][2]uint64{}, 0
	}
	r.XMM, r.YMMH = [16][2]uint64{}, [16][2]uint64{}
	if bv&(1<<1) != 0 {
		for i := range r.XMM {
			r.XMM[i] = get128(b[160+16*i:])
		}
	}
	if bv&(1<<2) != 0 {
		for i := range r.YMMH {
			r.YMMH[i] = get128(b[xsaveYMM+16*i:])
		}
	}
	if bv&(1<<1|1<<2) != 0 {
		r.getMXCSR(b)
	} else {
		r.XmmCS[1] = mxcsrDefault | mxcsrMask<<32
	}
}

func put128(b []byte, v [2]uint64) {
	binary.LittleEndian.PutUint64(b, v[0])
	binary.LittleEndian.PutUint64(b[8:], v[1])
}

func get128(b []byte) [2]uint64 {
	return [2]uint64{binary.LittleEndian.Uint64(b), binary.LittleEndian.Uint64(b[8:])}
}
