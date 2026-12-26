package container

import (
	"testing"

	"github.com/shibukawa/bacon/internal/kernel"
)

// TestAndroidImage: an Android image needs no options: binder and the
// privileges, then the phone's devices (AndroidDevices).
func TestAndroidImage(t *testing.T) {
	if !IsAndroid(map[string]string{"io.github.shibukawa.bacon.android": "14"}, nil) || !IsAndroid(nil, []string{"ANDROID_ROOT=/system"}) {
		t.Error("an Android image is not one")
	}
	if IsAndroid(nil, []string{"PATH=/bin"}) {
		t.Error("alpine is Android")
	}
	var s Spec
	if err := s.AndroidImage(); err != nil {
		t.Fatal(err)
	}
	s.AndroidDevices(nil)
	if !s.Android || s.Screen == nil || s.Audio != kernel.AudioAll || !s.Cameras || !s.Location || !s.Privileged || s.Caps == nil {
		t.Errorf("a phone without options: %+v", s)
	}
}
