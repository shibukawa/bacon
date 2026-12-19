package lockdown

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

// TestApply confines a copy of the test process (it cannot be undone) and
// checks what it may still do there (TestApplyChild).
func TestApply(t *testing.T) {
	dir := t.TempDir() // in /var/folders: a link away (/private/var)
	for _, d := range []string{"ro", "rw", "other"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, d, "f"), []byte(d), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A Unix socket that the child may not connect to, and one it may.
	for _, s := range []string{"other/sock", "rw/sock"} {
		l, err := net.Listen("unix", filepath.Join(dir, s))
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				c.Close()
			}
		}()
	}
	// A stand-in for bacon-stub, built like it: cat (a copy of /bin/cat
	// would be killed, as Apple's programs run only from the system).
	if err := os.Mkdir(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "bin", "stub.c")
	if err := os.WriteFile(src, []byte(stubCat), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cc", "-O2", "-o", filepath.Join(dir, "bin", "stub"), src).CombinedOutput(); err != nil {
		t.Skipf("no C compiler: %v %s", err, out)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestApplyChild$", "-test.v")
	cmd.Env = append(os.Environ(), "LOCKDOWN_TEST_DIR="+dir)
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatal(err)
	}
}

// stubCat copies its file argument, or its input, to its output.
const stubCat = `#include <fcntl.h>
#include <stdio.h>
#include <string.h>
#include <errno.h>
#include <unistd.h>
int main(int argc, char **argv) {
	int fd = 0;
	if (argc > 1 && (fd = open(argv[1], O_RDONLY)) < 0) {
		printf("%s\n", strerror(errno));
		return 1;
	}
	char b[256];
	ssize_t n;
	while ((n = read(fd, b, sizeof b)) > 0)
		write(1, b, n);
	return 0;
}
`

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
	p := Policy{
		Read:     []string{filepath.Join(dir, "ro")},
		Write:    []string{filepath.Join(dir, "rw")},
		Sockets:  []string{filepath.Join(dir, "rw", "sock")},
		Programs: []string{"/bin/echo"},
		Stubs:    []string{filepath.Join(dir, "bin", "stub")},
	}
	t.Logf("%s", profile(p))
	st, err := Apply(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%v", st)
	denied := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, syscall.EACCES) && !errors.Is(err, syscall.EPERM) {
			t.Errorf("%s: %v, want it denied", what, err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "ro", "f")); err != nil || string(b) != "ro" {
		t.Errorf("read of ro: %q, %v", b, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rw", "g"), []byte("x"), 0o644); err != nil {
		t.Errorf("write to rw: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "rw", "d"), 0o755); err != nil {
		t.Errorf("mkdir in rw: %v", err)
	}
	if err := os.Rename(filepath.Join(dir, "rw", "g"), filepath.Join(dir, "rw", "d", "g")); err != nil {
		t.Errorf("rename in rw: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "rw", "f")); err != nil {
		t.Errorf("remove in rw: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "other", "f")); err != nil {
		t.Errorf("stat of other: %v", err) // as with Landlock
	}
	_, err = os.ReadFile(filepath.Join(dir, "other", "f"))
	denied("read of other", err)
	_, err = os.ReadDir(filepath.Join(dir, "other"))
	denied("list of other", err)
	denied("write to ro", os.WriteFile(filepath.Join(dir, "ro", "g"), []byte("x"), 0o644))
	denied("remove in ro", os.Remove(filepath.Join(dir, "ro", "f")))
	denied("link from rw into other", os.Link(filepath.Join(dir, "rw", "d", "g"), filepath.Join(dir, "other", "g")))
	denied("rename from other into rw", os.Rename(filepath.Join(dir, "other", "f"), filepath.Join(dir, "rw", "h")))
	if home, err := os.UserHomeDir(); err == nil {
		_, err = os.ReadDir(home)
		denied("list of the home directory", err)
	}
	if b, err := os.ReadFile("/etc/hosts"); err != nil || len(b) == 0 {
		t.Errorf("read of /etc/hosts: %v", err) // the host's names
	}
	if f, err := os.OpenFile("/dev/null", os.O_WRONLY, 0); err != nil {
		t.Errorf("open of /dev/null: %v", err)
	} else {
		f.Close()
	}
	close(check)
	denied("read of other from an earlier thread", <-done)

	if out, err := exec.Command("/bin/echo", "hi").Output(); err != nil || strings.TrimSpace(string(out)) != "hi" {
		t.Errorf("exec of /bin/echo: %q, %v", out, err)
	}
	denied("exec of /bin/cat", exec.Command("/bin/cat", "/dev/null").Run())
	// The stub starts and works on what it was given, but may open nothing,
	// not even what this process may read.
	stub := exec.Command(filepath.Join(dir, "bin", "stub"))
	stub.Stdin = strings.NewReader("piped")
	if out, err := stub.Output(); err != nil || string(out) != "piped" {
		t.Errorf("stub: %q, %v", out, err)
	}
	for _, f := range []string{filepath.Join(dir, "ro", "f"), "/etc/hosts", "/dev/null"} {
		out, err := exec.Command(filepath.Join(dir, "bin", "stub"), f).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "Operation not permitted") {
			t.Errorf("stub reading %s: %q, %v, want it denied", f, out, err)
		}
	}
	if c, err := net.Dial("unix", filepath.Join(dir, "rw", "sock")); err != nil {
		t.Errorf("connect to rw/sock: %v", err)
	} else {
		c.Close()
	}
	_, err = net.Dial("unix", filepath.Join(dir, "other", "sock"))
	denied("connect to other/sock", err)
	denied("signal to the parent", syscall.Kill(os.Getppid(), syscall.SIGCONT))
	if err := syscall.Kill(os.Getpid(), syscall.SIGCONT); err != nil {
		t.Errorf("signal to itself: %v", err)
	}
}
