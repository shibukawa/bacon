package kernel

import (
	"encoding/binary"
	"errors"
	"testing"

	"github.com/shibukawa/bacon/internal/vm"
)

// TestFPFrame checks that a signal frame keeps the floating point state.
func TestFPFrame(t *testing.T) {
	r := vm.NewUserRegs(0, 0)
	r.ST[0] = [2]uint64{0x8000_0000_0000_0000, 0x3FFF}
	r.FpCS[0] |= 0x80 << 32
	for i := range r.XMM {
		r.XMM[i] = [2]uint64{uint64(i) + 1, uint64(i) + 100}
		r.YMMH[i] = [2]uint64{uint64(i) + 200, uint64(i) + 300}
	}
	noYMM := r
	noYMM.YMMH = [16][2]uint64{}

	// read returns a reader of the first n bytes of b.
	read := func(b []byte) func([]byte) error {
		return func(dst []byte) error {
			if len(dst) > len(b) {
				return errors.New("fault")
			}
			copy(dst, b)
			return nil
		}
	}
	get := func(b []byte, avx bool) vm.Regs {
		t.Helper()
		got := vm.NewUserRegs(0, 0)
		got.YMMH[5] = [2]uint64{9, 9} // the handler's
		if err := getFPFrame(&got, avx, read(b)); err != nil {
			t.Fatal(err)
		}
		return got
	}

	b, flags := fpFrame(&r, true)
	if flags != 1 || len(b) != 836 {
		t.Errorf("AVX frame: flags %d, %d bytes", flags, len(b))
	}
	if get(b, true) != r {
		t.Error("the AVX frame lost state")
	}
	if get(b[:vm.FxsaveSize], true) != noYMM {
		t.Error("a frame cut to the FXSAVE area must restore that, and clear the rest")
	}
	noMagic2 := append([]byte(nil), b...)
	binary.LittleEndian.PutUint32(noMagic2[vm.XsaveSize:], 0)
	if get(noMagic2, true) != noYMM {
		t.Error("a frame without the second magic number has only the FXSAVE area")
	}
	b, flags = fpFrame(&r, false)
	if flags != 0 || len(b) != vm.FxsaveSize || get(b, false) != noYMM {
		t.Error("frame without AVX")
	}
}
