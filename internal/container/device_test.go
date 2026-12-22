package container

import (
	"testing"

	"github.com/shibukawa/bacon/internal/kernel"
)

func TestAddDevice(t *testing.T) {
	for _, c := range []struct {
		dev   string
		audio kernel.AudioMode
		ok    bool
	}{
		{"/dev/snd", kernel.AudioAll, true},
		{"/dev/snd/", kernel.AudioAll, true},
		{"/dev/snd:/dev/snd:rwm", kernel.AudioAll, true},
		{"/dev/snd:rw", kernel.AudioAll, true},
		{"/dev/snd/pcmC0D0p", kernel.AudioOutput, true},
		{"/dev/snd:/dev/sound", 0, false},
		{"/dev/binder", 0, true},
		{"/dev/fuse", 0, false},
	} {
		var s Spec
		if err := s.AddDevice(c.dev); (err == nil) != c.ok || s.Audio != c.audio {
			t.Errorf("%s: audio %d, error %v", c.dev, s.Audio, err)
		}
	}
}
