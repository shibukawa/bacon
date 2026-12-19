package lockdown

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// TestRun confines a copy of the test process as the GPU helper is: it may
// start the programs it is told, which are confined too, and has no network.
func TestRun(t *testing.T) {
	if abi, err := landlockABI(); err != nil || abi < 1 {
		t.Skip("no Landlock")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "secret"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link("/bin/true", filepath.Join(dir, "true")); err != nil {
		b, err := os.ReadFile("/bin/true")
		if err != nil {
			t.Skip(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "true"), b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestRunChild$", "-test.v")
	cmd.Env = append(os.Environ(), "LOCKDOWN_TEST_RUN="+dir)
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatal(err)
	}
}

func TestRunChild(t *testing.T) {
	dir := os.Getenv("LOCKDOWN_TEST_RUN")
	if dir == "" {
		t.Skip("run by TestRun")
	}
	if _, err := Apply(Policy{Exec: true, Offline: true, Run: []string{"/bin", "/usr/bin", "/lib", "/lib64", "/usr/lib"}, Devices: []string{"/dev/null"}}); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/bin/true").CombinedOutput(); err != nil {
		t.Errorf("a program it may start: %v %s", err, out)
	}
	if err := exec.Command(filepath.Join(dir, "true")).Run(); !errors.Is(err, unix.EACCES) {
		t.Errorf("another program: %v", err)
	}
	if err := exec.Command("/bin/cat", filepath.Join(dir, "secret")).Run(); err == nil {
		t.Error("a program it started reads other files")
	}
	for _, family := range []int{unix.AF_INET, unix.AF_INET6, unix.AF_NETLINK} {
		if fd, err := unix.Socket(family, unix.SOCK_DGRAM, 0); err != unix.EPERM {
			unix.Close(fd)
			t.Errorf("socket of family %d: %v", family, err)
		}
	}
	p, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	unix.Close(p[0])
	unix.Close(p[1])
	if fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0); err != nil {
		t.Errorf("Unix socket: %v", err)
	} else {
		unix.Close(fd)
	}
	// Mesa asks and goes on without: it must not be a signal (arm64).
	if _, _, e := unix.Syscall(unix.SYS_KCMP, 0, 0, 0); e != unix.EPERM {
		t.Errorf("kcmp: %v", e)
	}
}
