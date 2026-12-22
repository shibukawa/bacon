package vfs

import (
	"os"
	"path/filepath"
	"testing"
)

// HostChild finds a file of a host directory by its name alone, and a later
// listing of the directory keeps that node: it may be mounted already.
func TestHostChild(t *testing.T) {
	d := t.TempDir()
	os.WriteFile(filepath.Join(d, "a.txt"), []byte("hi"), 0o644)
	os.WriteFile(filepath.Join(d, "b.txt"), []byte("ho"), 0o644)
	p, err := NewHostDir(d)
	if err != nil {
		t.Fatal(err)
	}
	a := p.HostChild("a.txt")
	if a == nil || a.IsDir() {
		t.Fatalf("HostChild: %v", a)
	}
	if p.HostChild("none") != nil {
		t.Error("HostChild found a file that is not there")
	}
	if got := p.Names(); len(got) != 2 {
		t.Errorf("names after the listing: %v", got)
	}
	if p.Child("a.txt") != a {
		t.Error("the listing replaced the node of a.txt")
	}
	if p.HostChild("b.txt") != p.Child("b.txt") {
		t.Error("HostChild and Child give different nodes after the listing")
	}
}
