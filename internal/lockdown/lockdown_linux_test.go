package lockdown

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

// TestApply confines a copy of the test process (it cannot be undone) and
// checks what it may still do there (TestApplyChild).
func TestApply(t *testing.T) {
	if abi, err := landlockABI(); err != nil || abi < 1 {
		t.Skip("no Landlock")
	}
	// With LANDLOCK_RESTRICT_SELF_TSYNC, and as on a kernel without it.
	for _, tsync := range []string{"", "no"} {
		dir := t.TempDir()
		for _, d := range []string{"ro", "rw", "other"} {
			if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, d, "f"), []byte(d), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestApplyChild$", "-test.v")
		cmd.Env = append(os.Environ(), "LOCKDOWN_TEST_DIR="+dir, "LOCKDOWN_TEST_NO_TSYNC="+tsync)
		out, err := cmd.CombinedOutput()
		t.Logf("%s", out)
		if err != nil {
			t.Fatalf("no tsync %q: %v", tsync, err)
		}
	}
}

func TestApplyChild(t *testing.T) {
	dir := os.Getenv("LOCKDOWN_TEST_DIR")
	if dir == "" {
		t.Skip("run by TestApply")
	}
	// A thread that exists before: the confinement must reach it too.
	ready, check, done := make(chan struct{}), make(chan struct{}), make(chan error)
	go func() {
		runtime.LockOSThread()
		close(ready)
		<-check
		_, err := os.ReadFile(filepath.Join(dir, "other", "f"))
		done <- err
	}()
	<-ready
	noTsync = os.Getenv("LOCKDOWN_TEST_NO_TSYNC") != ""
	st, err := Apply(Policy{Read: []string{filepath.Join(dir, "ro")}, Write: []string{filepath.Join(dir, "rw")}})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%v", st)
	if !st.Seccomp && runtime.GOARCH == "amd64" {
		t.Error("no seccomp filter")
	}
	denied := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, unix.EACCES) && !errors.Is(err, unix.EPERM) {
			t.Errorf("%s: %v, want it denied", what, err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "ro", "f")); err != nil || string(b) != "ro" {
		t.Errorf("read of ro: %q, %v", b, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rw", "g"), []byte("x"), 0o644); err != nil {
		t.Errorf("write to rw: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "rw", "f")); err != nil {
		t.Errorf("remove in rw: %v", err)
	}
	_, err = os.ReadFile(filepath.Join(dir, "other", "f"))
	denied("read of other", err)
	denied("write to ro", os.WriteFile(filepath.Join(dir, "ro", "g"), []byte("x"), 0o644))
	_, err = os.ReadFile("/etc/hostname")
	denied("read of /etc/hostname", err)
	close(check)
	denied("read of other from an earlier thread", <-done)
	if runtime.GOARCH == "amd64" {
		denied("unshare", unix.Unshare(unix.CLONE_NEWUSER))
		denied("exec", exec.Command("/bin/true").Run())
	}
}
