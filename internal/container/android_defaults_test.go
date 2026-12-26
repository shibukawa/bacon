package container

import (
	"testing"

	"github.com/shibukawa/bacon/internal/kernel"
)

func TestAndroidDefaults(t *testing.T) {
	if !IsAndroid(map[string]string{"io.github.shibukawa.bacon.android": "14"}, nil) || !IsAndroid(nil, []string{"ANDROID_ROOT=/system"}) {
		t.Error("an Android image is not one")
	}
	if IsAndroid(nil, []string{"PATH=/bin"}) {
		t.Error("alpine is Android")
	}
	var s Spec
	if err := s.AndroidDefaults(nil); err != nil {
		t.Fatal(err)
	}
	if !s.Android || s.Screen == nil || s.Audio != kernel.AudioAll || !s.Cameras || !s.Privileged || s.Caps == nil {
		t.Errorf("a phone without options: %+v", s)
	}
	var quiet Spec
	quiet.AndroidDefaults(map[string]string{"bacon.audio": "output", "bacon.camera": "off"})
	if quiet.Audio != kernel.AudioOutput || quiet.Cameras {
		t.Errorf("turned off: audio %v, cameras %v", quiet.Audio, quiet.Cameras)
	}
	var mute Spec
	mute.AndroidDefaults(map[string]string{"bacon.audio": "off"})
	if mute.Audio != kernel.AudioNone {
		t.Errorf("no sound: %v", mute.Audio)
	}
}
