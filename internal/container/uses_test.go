package container

import "testing"

func TestUsesAndroidVideo(t *testing.T) {
	var s Spec
	if s.Uses().Video {
		t.Error("a container without devices uses the codecs")
	}
	if err := s.AndroidImage(); err != nil {
		t.Fatal(err)
	}
	if !s.Uses().Video {
		t.Error("Android's codecs are kept from it")
	}
}
