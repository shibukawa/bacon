package kernel

import (
	"strings"
	"testing"
)

func TestMicBootconfig(t *testing.T) {
	in := []byte("androidboot.hardware=ranchu\n")
	const sku = "androidboot.product.vendor.sku=" + noMicSKU + "\n"
	for _, c := range []struct {
		name  string
		snd   *sndCard
		nomic bool
	}{
		{"with a microphone", &sndCard{mode: AudioAll}, false},
		{"playback only", &sndCard{mode: AudioOutput}, true},
		{"no sound", nil, true},
	} {
		k := &Kernel{snd: c.snd}
		got := string(k.micBootconfig(in))
		if !strings.HasPrefix(got, string(in)) {
			t.Errorf("%s: the image's parameters are gone:\n%s", c.name, got)
		}
		if strings.Contains(got, sku) != c.nomic {
			t.Errorf("%s: %q", c.name, got)
		}
	}
}
