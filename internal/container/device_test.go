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

func TestAndroidDevices(t *testing.T) {
	var plain Spec
	plain.AndroidDevices(nil)
	if plain.Screen != nil || plain.Audio != kernel.AudioNone || plain.Cameras || plain.Location {
		t.Errorf("a container without binder got devices: %+v", plain)
	}
	var s Spec
	if err := s.AddDevice("/dev/binder"); err != nil {
		t.Fatal(err)
	}
	s.AndroidDevices(nil)
	if s.Screen == nil || s.Audio != kernel.AudioAll || !s.Cameras || !s.Location {
		t.Errorf("android without labels: screen %v audio %d cameras %v location %v", s.Screen, s.Audio, s.Cameras, s.Location)
	}
	var off Spec
	off.AddDevice("/dev/binder")
	off.AddDevice("/dev/snd/pcmC0D0p")
	off.AndroidDevices(map[string]string{LabelScreen: "off", LabelSound: "off", LabelCamera: "no", LabelLocation: "false"})
	if off.Screen != nil || off.Audio != kernel.AudioOutput || off.Cameras || off.Location {
		t.Errorf("android with labels off: screen %v audio %d cameras %v location %v", off.Screen, off.Audio, off.Cameras, off.Location)
	}
	if err := off.SetScreen("off"); err != nil {
		t.Error(err)
	}
}
