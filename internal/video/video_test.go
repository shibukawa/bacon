package video

import (
	"bytes"
	"encoding/hex"
	"math/rand"
	"testing"

	"github.com/shibukawa/hwmediacodec"
)

func TestStreamSize(t *testing.T) {
	for _, c := range []struct {
		name  string
		codec hwmediacodec.Codec
		sps   string
		w, h  int
	}{
		{"x264 High", hwmediacodec.H264, "6764001eacd940a02ff970110000030001000003003c0f162d96", 640, 360},
		{"NVENC Main", hwmediacodec.H264, "674d402a965280f0044fcb808800001f40000ea607000003002dc6c00000f42405de5c14", 1920, 1080},
		{"AMD Main", hwmediacodec.H264, "674d042ae900f0044fcbff80008000a040000003004000001e23c2211a80", 1920, 1080},
		{"NVENC HEVC", hwmediacodec.HEVC, "4201010140000003000003000003000003007ba003c0801107cb965d29084645fd0c0404000003000400000300f020", 1920, 1080},
		{"AMD HEVC", hwmediacodec.HEVC, "420101016000000300b000000300000300baa003c0801107cbcb92429592e2010000030001000003003cc4", 1920, 1080},
	} {
		sps, _ := hex.DecodeString(c.sps)
		au := append([]byte{0, 0, 0, 1, 9, 0x10, 0, 0, 0, 1}, sps...) // a delimiter first
		if c.codec == hwmediacodec.HEVC {
			au[4], au[5] = 35<<1, 1
		}
		au = append(au, 0, 0, 1, 0x68, 0xce)
		if w, h, ok := StreamSize(c.codec, au); !ok || w != c.w || h != c.h {
			t.Errorf("%s: %dx%d %v", c.name, w, h, ok)
		}
		// Damaged input must not panic or loop.
		r := rand.New(rand.NewSource(1))
		for i := 0; i < 20000; i++ {
			b := bytes.Clone(au[:r.Intn(len(au)+1)])
			for n := r.Intn(4); n > 0 && len(b) > 0; n-- {
				b[r.Intn(len(b))] = byte(r.Int())
			}
			StreamSize(c.codec, b)
		}
	}
	if _, _, ok := StreamSize(hwmediacodec.H264, []byte{0, 0, 1, 0x41, 1, 2, 3, 4}); ok {
		t.Error("size without parameter sets")
	}
}

func TestChroma(t *testing.T) {
	const w, h = 4, 2
	nv := []byte{1, 2, 3, 4, 5, 6, 7, 8, 10, 20, 11, 21}
	i420 := make([]byte, len(nv))
	NV12ToI420(i420, nv, w, h)
	if want := []byte{1, 2, 3, 4, 5, 6, 7, 8, 10, 11, 20, 21}; !bytes.Equal(i420, want) {
		t.Errorf("I420 %v", i420)
	}
	back := make([]byte, len(nv))
	I420ToNV12(back, i420, w, h)
	if !bytes.Equal(back, nv) {
		t.Errorf("NV12 %v", back)
	}
}
