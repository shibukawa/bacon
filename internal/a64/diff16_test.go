//go:build arm64 && (darwin || linux)

package a64

import (
	"testing"

	"github.com/shibukawa/bacon/internal/a64/native"
)

// Half precision is checked with random FPCR settings (rounding mode, FZ,
// FZ16, DN, AHP), and FPSR in full.

// halfValue returns an interesting half-precision pattern.
func (d *differ) halfValue() uint64 {
	sign := uint64(d.rnd.IntN(2)) << 15
	switch d.rnd.IntN(14) {
	case 0:
		return sign
	case 1:
		return sign | 0x7C00 // infinity
	case 2:
		return sign | 0x7E00 | uint64(d.rnd.IntN(0x200)) // qNaN
	case 3:
		return sign | 0x7C01 | uint64(d.rnd.IntN(0x1FF)) // sNaN
	case 4:
		return sign | uint64(d.rnd.IntN(0x400)) // subnormal
	case 5:
		return sign | 0x7800 | uint64(d.rnd.IntN(0x400)) // large
	case 6:
		return sign | 0x3C00 + uint64(d.rnd.IntN(64)) - 32 // around one
	case 7:
		return sign | uint64(d.rnd.IntN(0x800)) + 0x200 // around the smallest normal
	case 8:
		return (&CPU{}).cvtToHalf(b32(float32(d.rnd.IntN(200)-100)), false) // integers
	default:
		return uint64(d.rnd.Uint32() & 0xFFFF)
	}
}

// fpcrValue returns a random FPCR: rounding mode, FZ, FZ16, DN, AHP.
func (d *differ) fpcrValue() uint64 {
	if d.rnd.IntN(3) == 0 {
		return 0
	}
	return uint64(d.rnd.IntN(4))<<22 | uint64(d.rnd.IntN(2))<<19 | uint64(d.rnd.IntN(2))<<24 |
		uint64(d.rnd.IntN(2))<<25 | uint64(d.rnd.IntN(2))<<26
}

func (d *differ) fp16State() native.State {
	st := d.randomState()
	for i := range st.V {
		for h := 0; h < 2; h++ {
			var v uint64
			switch d.rnd.IntN(5) {
			case 0: // single and double precision, for conversions and FMLAL
				v = d.fpValue()
			default:
				for k := 0; k < 4; k++ {
					v |= d.halfValue() << (16 * k)
				}
			}
			st.V[i][h] = v
		}
	}
	for _, r := range []int{3, 4, 5} { // integers to convert
		st.X[r] = uint64(int64(d.rnd.NormFloat64() * 3e4))
	}
	st.X[6] = 1<<63 - uint64(d.rnd.IntN(4096)) // conversions to round
	st.FPCR = d.fpcrValue()
	return st
}

func TestDiffFP16(t *testing.T) {
	d := newDiffer(t)
	q, u, a2 := f(30, 1), f(29, 1), f(23, 1)
	families := []template{
		{"h 2 source", 0x1EE00800, []field{vm, f(12, 4), vn, vd}},
		{"h 3 source", 0x1FC00000, []field{f(21, 1), vm, f(15, 1), va, vn, vd}},
		{"h 1 source", 0x1EE04000, []field{f(15, 6), vn, vd}},
		{"h fcmp", 0x1EE02000, []field{vm, vn, f(3, 2)}},
		{"h fccmp", 0x1EE00400, []field{vm, f(12, 4), vn, f(4, 1), f(0, 4)}},
		{"h fcsel", 0x1EE00C00, []field{vm, f(12, 4), vn, vd}},
		{"h fmov imm", 0x1EE01000, []field{f(13, 8), vd}},
		{"h <-> int", 0x1EE00000, []field{f(31, 1), f(19, 2), f(16, 3), rn, rd}},
		{"h <-> fixed", 0x1EC00000, []field{f(31, 1), f(19, 2), f(16, 3), f(10, 6), rn, rd}},
		{"fcvt s/d to h", 0x1E23C000, []field{f(22, 1), vn, vd}},
		{"fcvtn, fcvtl h", 0x0E216800, []field{q, f(12, 1), vn, vd}},
		{"h three same", 0x0E400400, []field{q, u, a2, vm, f(11, 3), vn, vd}},
		{"h scalar three same", 0x5E400400, []field{u, a2, vm, f(11, 3), vn, vd}},
		{"h two misc", 0x0E780800, []field{q, u, a2, f(12, 5), vn, vd}},
		{"h scalar two misc", 0x5E780800, []field{u, a2, f(12, 5), vn, vd}},
		{"h across lanes", 0x0E30C800, []field{q, f(22, 2), f(12, 2), vn, vd}},
		{"h scalar pairwise", 0x5E30C800, []field{f(22, 2), f(12, 2), vn, vd}},
		{"h by element", 0x0F000000, []field{q, u, f(20, 2), f(16, 4), f(12, 4), f(11, 1), vn, vd}},
		{"h scalar by element", 0x5F000000, []field{u, f(20, 2), f(16, 4), f(12, 4), f(11, 1), vn, vd}},
		{"h shift fixed", 0x0F10E400, []field{q, u, f(16, 4), f(11, 2), vn, vd}},
		{"h scalar shift fixed", 0x5F10E400, []field{u, f(16, 4), f(11, 2), vn, vd}},
		{"h fmov vector imm", 0x0F00FC00, []field{q, f(16, 3), f(5, 5), vd}},
		{"fmlal, fmlsl", 0x0E20EC00, []field{q, a2, vm, vn, vd}},
		{"fmlal2, fmlsl2", 0x2E20CC00, []field{q, a2, vm, vn, vd}},
		{"fmlal by element", 0x0F800000, []field{q, u, f(20, 2), f(16, 4), f(14, 2), f(11, 1), vn, vd}},
	}
	d.runState(families, 6000, d.fp16State)
}
