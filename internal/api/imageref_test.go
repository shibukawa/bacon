package api

import "testing"

// TestImageRef: docker commit with a tag but no repository is refused, as by
// Docker.
func TestImageRef(t *testing.T) {
	if _, err := imageRef("", "v1"); code(err) != 400 {
		t.Errorf("a tag without a repository: %v", err)
	}
	if ref, err := imageRef("app", "v1"); err != nil || ref != "app:v1" {
		t.Errorf("app v1: %q, %v", ref, err)
	}
	if ref, err := imageRef("", ""); err != nil || ref != "" {
		t.Errorf("nothing: %q, %v", ref, err)
	}
}
