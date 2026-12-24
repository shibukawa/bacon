package kernel

import (
	"strings"
	"testing"
)

func TestMediaBootconfig(t *testing.T) {
	in := []byte("androidboot.hardware=ranchu\n")
	for _, c := range []struct {
		codecs  gfCodecSet
		want    []string
		without []string
	}{
		{gfCodecSet{gfCodecH264: true, gfCodecHEVC: true, gfCodecAV1: true, gfCodecEncH264: true, gfCodecEncHEVC: true},
			[]string{"androidboot.qemu.hwcodec.avcdec=2", "androidboot.qemu.hwcodec.hevcdec=2",
				"androidboot.bacon.codecs=avcdec,hevcdec,av1dec,avcenc,hevcenc"}, nil},
		// A host without HEVC (and AV1): Android is told of neither.
		{gfCodecSet{gfCodecH264: true, gfCodecEncH264: true},
			[]string{"androidboot.qemu.hwcodec.avcdec=2", "androidboot.bacon.codecs=avcdec,avcenc"},
			[]string{"hevcdec=2", "hevc"}},
		{gfCodecSet{}, []string{"androidboot.bacon.codecs=none"}, []string{"hwcodec"}},
	} {
		got := string(mediaBootconfig(in, c.codecs))
		if !strings.HasPrefix(got, string(in)) {
			t.Errorf("%v: the image's parameters are gone:\n%s", c.codecs, got)
		}
		for _, w := range c.want {
			if !strings.Contains(got, w+"\n") {
				t.Errorf("%v: no %s in\n%s", c.codecs, w, got)
			}
		}
		for _, w := range c.without {
			if strings.Contains(got, w) {
				t.Errorf("%v: %s in\n%s", c.codecs, w, got)
			}
		}
	}
}

// A codec that the host has not gets no context, decoder or encoder.
func TestGoldfishMediaRefusesCodecsTheHostHasNot(t *testing.T) {
	m := newGfMedia(t.Logf, nil)
	m.codecs = gfCodecSet{gfCodecH264: true}
	defer m.close()
	mem := make(gfTestMem, gfTestBlock)
	for _, typ := range []uint8{gfCodecHEVC, gfCodecAV1, gfCodecEncH264, gfCodecEncHEVC} {
		g := &gfGuest{t: t, m: m, mem: mem, typ: typ}
		g.send(gfOpInit, 100, 320, 180, 320, 180, 0)
		if h := g.ret(0); h != 0 {
			t.Errorf("codec type %d: handle %d", typ, h)
		}
	}
	if len(m.ctxs)+len(m.encs) != 0 {
		t.Errorf("%d contexts", len(m.ctxs)+len(m.encs))
	}
}

// What the host probes is what the tests' decoders and encoders find.
func TestHostCodecs(t *testing.T) {
	t.Logf("this host: %s", strings.Join(hostCodecs().names(), ","))
}

func TestCodecSetOnly(t *testing.T) {
	all := gfCodecSet{gfCodecH264: true, gfCodecHEVC: true, gfCodecAV1: true, gfCodecEncH264: true, gfCodecEncHEVC: true}
	for list, want := range map[string]string{
		"":               "avcdec,hevcdec,av1dec,avcenc,hevcenc",
		"avcdec, avcenc": "avcdec,avcenc",
		"none":           "",
		"avcdec,vp9dec":  "avcdec",
	} {
		if got := strings.Join(all.only(list).names(), ","); got != want {
			t.Errorf("%q: %q, want %q", list, got, want)
		}
	}
	if got := (gfCodecSet{gfCodecH264: true}).only("avcdec,hevcdec").names(); len(got) != 1 {
		t.Errorf("the host's HEVC came from the list: %v", got)
	}
}
