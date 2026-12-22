package container

import (
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/kernel"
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

// TestAndroidKernel checks the rest of what Android's init needs, in a
// privileged container as Android runs in.
func TestAndroidKernel(t *testing.T) {
	out := runGuestGoWith(t, "binder", func(s *Spec) {
		s.AddDevice("/dev/binder")
		caps, err := kernel.ContainerCaps(true, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		s.Caps, s.Privileged = &caps, true
		s.Cmd = append(s.Cmd, "-android")
	})
	if !strings.Contains(out, "ok") {
		t.Fatalf("output: %q", out)
	}
}

// TestAndroidBpf checks bpf(2) as Android's bpfloader and netd use it: maps
// that work, pins, programs that are taken (and never run).
func TestAndroidBpf(t *testing.T) {
	out := runGuestGoWith(t, "binder", func(s *Spec) {
		s.AddDevice("/dev/binder")
		caps, err := kernel.ContainerCaps(true, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		s.Caps, s.Privileged = &caps, true
		s.Cmd = append(s.Cmd, "-bpf")
	})
	if !strings.Contains(out, "ok") {
		t.Fatalf("output: %q", out)
	}
}
