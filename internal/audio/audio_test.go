package audio

import (
	"math"
	"testing"
)

func TestSampleRoundTrip(t *testing.T) {
	in := []float32{0, 0.5, -0.5, 0.001, -0.001, 0.999, -1, 0.25}
	for e, tol := range map[Encoding]float64{
		U8: 1. / 128, S8: 1. / 128, S16LE: 1e-4, S16BE: 1e-4, S24LE: 1e-6, S24BE: 1e-6,
		S24In32LE: 1e-6, S24In32BE: 1e-6, S32LE: 1e-6, S32BE: 1e-6, F32LE: 0, F32BE: 0,
		ALaw: 0.02, MuLaw: 0.02,
	} {
		b := make([]byte, len(in)*e.Size())
		e.Encode(b, in)
		out := make([]float32, len(in))
		e.Decode(out, b)
		for i := range in {
			if math.Abs(float64(in[i]-out[i])) > tol {
				t.Errorf("encoding %d: %g -> %g", e, in[i], out[i])
			}
		}
		e.Silence(b)
		e.Decode(out, b)
		if math.Abs(float64(out[0])) > 3e-4 {
			t.Errorf("encoding %d: silence is %g", e, out[0])
		}
	}
}

func TestClipping(t *testing.T) {
	b := make([]byte, 6)
	S16LE.Encode(b, []float32{2, -2, float32(math.NaN())})
	out := make([]float32, 3)
	S16LE.Decode(out, b)
	if out[0] < 0.999 || out[1] != -1 || out[2] != 0 {
		t.Fatal(out)
	}
}

// Every G.711 code must survive decoding and encoding.
func TestG711Codes(t *testing.T) {
	for i := 0; i < 256; i++ {
		if got := alawEncode(alawDecode(byte(i))); got != byte(i) {
			t.Errorf("A-law %#x -> %#x", i, got)
		}
		if got := mulawEncode(mulawDecode(byte(i))); got != byte(i) && i != 0x7f { // 0x7f is negative zero
			t.Errorf("mu-law %#x -> %#x", i, got)
		}
	}
}

func TestChannelOrder(t *testing.T) {
	// ALSA's 5.1 order is FL FR RL RR FC LFE.
	f := Format{Channels: 6, Layout: []uint32{FrontLeft, FrontRight, BackLeft, BackRight, FrontCenter, LFE}}
	mask, perm := f.order()
	if mask != 0x3f {
		t.Fatalf("mask %#x", mask)
	}
	dst := make([]float32, 6)
	permute(dst, []float32{0, 1, 2, 3, 4, 5}, perm)
	for i, want := range []float32{0, 1, 4, 5, 2, 3} {
		if dst[i] != want {
			t.Fatal(dst)
		}
	}
	back := make([]float32, 6)
	permute(back, dst, inverse(perm))
	for i := range back {
		if back[i] != float32(i) {
			t.Fatal(back)
		}
	}
}
