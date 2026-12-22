package container

import (
	"strings"
	"testing"
)

// TestBinder runs testdata/binder: a context manager, a server and a client
// in three processes, talking through /dev/binder.
func TestBinder(t *testing.T) {
	out := runGuestGoWith(t, "binder", func(s *Spec) {
		if err := s.AddDevice("/dev/binder"); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "ok") {
		t.Fatalf("output: %q", out)
	}
}

// TestSELinuxFS checks what libselinux looks for: the file system by its
// magic number, the status page and an access that is allowed, and the
// label of a process.
func TestSELinuxFS(t *testing.T) {
	out := runGuestGoWith(t, "binder", func(s *Spec) {
		s.AddDevice("/dev/binder")
		s.Cmd = append(s.Cmd, "-selinux")
	})
	if !strings.Contains(out, "ok") {
		t.Fatalf("output: %q", out)
	}
}
