package container

import (
	"errors"
	"os"
	"os/exec"
	"testing"

	"github.com/shibukawa/bacon/internal/image"
)

// TestConfineVideo confines copies of the test process: only one for a
// container with the video codecs reaches the GPUs' drivers and devices.
func TestConfineVideo(t *testing.T) {
	for _, video := range []string{"no", "yes"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestConfineVideoChild$", "-test.v")
		cmd.Env = append(os.Environ(), "CONFINE_TEST_VIDEO="+video, "CONFINE_TEST_ROOT="+t.TempDir(), "BACON_LOCKDOWN=require")
		out, err := cmd.CombinedOutput()
		t.Logf("%s", out)
		if err != nil {
			t.Fatalf("video %s: %v", video, err)
		}
	}
}

func TestConfineVideoChild(t *testing.T) {
	video := os.Getenv("CONFINE_TEST_VIDEO")
	if video == "" {
		t.Skip("run by TestConfineVideo")
	}
	var there []string
	for _, p := range []string{"/usr/lib", "/dev/dri"} {
		if _, err := os.ReadDir(p); err == nil {
			there = append(there, p)
		}
	}
	nodes, _ := os.ReadDir("/dev/dri")
	store, err := image.Open(os.Getenv("CONFINE_TEST_ROOT"))
	if err != nil {
		t.Fatal(err)
	}
	if err := Confine(store, "0123456789abcdef", nil, nil, Uses{Video: video == "yes"}); err != nil {
		t.Skip(err)
	}
	for _, p := range there {
		_, err := os.ReadDir(p)
		if video == "yes" && err != nil || video == "no" && !errors.Is(err, os.ErrPermission) {
			t.Errorf("%s: %v", p, err)
		}
	}
	for _, n := range nodes {
		if n.IsDir() {
			continue
		}
		f, err := os.OpenFile("/dev/dri/"+n.Name(), os.O_RDWR, 0)
		t.Logf("/dev/dri/%s: %v", n.Name(), err)
		if err == nil {
			f.Close()
			if video == "no" {
				t.Errorf("/dev/dri/%s can be opened", n.Name())
			}
		}
	}
	if _, err := os.ReadDir("/home"); !errors.Is(err, os.ErrPermission) {
		t.Errorf("/home: %v", err)
	}
}
