//go:build darwin || linux

package container

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// Locks of files in bind mounts hold on the host (kernel/hostlocks.go,
// vfs/hostlock.go): against another container and against host programs.
// testdata/hostlock does the guest's part.

// startHostlock starts testdata/hostlock in a container of its own with dir
// as /mnt; wait waits for it and checks that it printed "ok".
func startHostlock(t *testing.T, dir string, args ...string) (wait func()) {
	t.Helper()
	g := guestImage(t, "hostlock")
	store, im := g.store, g.im
	var out syncBuf
	spec := Spec{Image: im, Cmd: append([]string{"/hostlock"}, args...), RAM: 256 << 20, MemFS: true,
		Stdout: &out, Stderr: &out, Binds: []Bind{{Host: dir, Guest: "/mnt"}}}
	c, err := Create(store, testID(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		c.Close()
		c.Remove()
		t.Fatal(err)
	}
	done := false
	wait = func() {
		if done {
			return
		}
		done = true
		code := c.Wait()
		c.Close()
		c.Remove()
		if code != 0 || out.String() != "ok\n" {
			t.Errorf("hostlock %v: exit code %d, output %q", args, code, out.String())
		}
	}
	t.Cleanup(func() {
		if !done {
			done = true
			t.Logf("hostlock %v, still running: %q", args, out.String())
			c.Close()
			c.Remove()
		}
	})
	return wait
}

func lockDir(t *testing.T) string {
	dir := t.TempDir()
	for _, name := range []string{"f", "g"} {
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, 200), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// awaitFile waits for the file name in dir.
func awaitFile(t *testing.T, dir, name string) {
	t.Helper()
	for end := time.Now().Add(2 * time.Minute); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return
		}
	}
	t.Fatalf("no %s", name)
}

func markFile(t *testing.T, dir, name string) {
	if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// waits checks the waits of "hostlock try" for a holder that gives up its
// locks on release1 and release2.
func waits(t *testing.T, dir string) {
	t.Helper()
	awaitFile(t, dir, "tried")
	for i, step := range []string{"1", "2"} {
		time.Sleep(300 * time.Millisecond)
		if _, err := os.Stat(filepath.Join(dir, "got"+step)); err == nil {
			t.Fatalf("lock %d got while held", i+1)
		}
		markFile(t, dir, "release"+step)
		awaitFile(t, dir, "got"+step)
	}
}

// TestHostLocksContainers runs two containers on one bind mount: one holds a
// write lock and a flock lock, the other sees them, then waits for them. The
// holder runs in another process (TestHostLockContainer), as containers do:
// a process can have one virtual machine only.
func TestHostLocksContainers(t *testing.T) {
	dir := lockDir(t)
	cmd := helper(t, "^TestHostLockContainer$", "BACON_LOCK_CONTAINER="+dir)
	awaitFile(t, dir, "held")
	trier := startHostlock(t, dir, "try")
	waits(t, dir)
	trier()
	if err := cmd.Wait(); err != nil {
		t.Errorf("holder: %v", err)
	}
}

// TestHostLockContainer is the holder of TestHostLocksContainers.
func TestHostLockContainer(t *testing.T) {
	dir := os.Getenv("BACON_LOCK_CONTAINER")
	if dir == "" {
		t.Skip("run by TestHostLocksContainers")
	}
	startHostlock(t, dir, "hold")()
}

// helper runs the test run of this test binary with env, as a process of
// its own.
func helper(t *testing.T, run, env string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run="+run, "-test.v")
	cmd.Env = append(os.Environ(), env)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	return cmd
}

// TestHostLocksHostHolds has a host process hold the locks.
func TestHostLocksHostHolds(t *testing.T) {
	dir := lockDir(t)
	cmd := helper(t, "^TestHostLockHelper$", "BACON_LOCK_HELPER="+dir)
	awaitFile(t, dir, "held")
	// On macOS flock(2) and record locks of the host meet: the separation
	// of the two kinds that the guest checks holds between containers only.
	args := []string{"try"}
	if runtime.GOOS == "darwin" {
		args = append(args, "host")
	}
	trier := startHostlock(t, dir, args...)
	waits(t, dir)
	trier()
	if err := cmd.Wait(); err != nil {
		t.Errorf("helper: %v", err)
	}
}

// TestHostLockHelper is the host process of TestHostLocksHostHolds: a POSIX
// write lock of f and a flock lock of g, given up on release1 and release2.
func TestHostLockHelper(t *testing.T) {
	dir := os.Getenv("BACON_LOCK_HELPER")
	if dir == "" {
		t.Skip("run by TestHostLocksHostHolds")
	}
	f, err := os.OpenFile(filepath.Join(dir, "f"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	g, err := os.OpenFile(filepath.Join(dir, "g"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	l := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &l); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(g.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	markFile(t, dir, "held")
	awaitFile(t, dir, "release1")
	l.Type = syscall.F_UNLCK
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &l); err != nil {
		t.Fatal(err)
	}
	awaitFile(t, dir, "release2")
	syscall.Flock(int(g.Fd()), syscall.LOCK_UN)
}

// TestHostLocksGuestHolds has a container hold the locks and the host see
// them.
func TestHostLocksGuestHolds(t *testing.T) {
	dir := lockDir(t)
	holder := startHostlock(t, dir, "hold")
	awaitFile(t, dir, "held")
	f, err := os.OpenFile(filepath.Join(dir, "f"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	g, err := os.Open(filepath.Join(dir, "g"))
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	// The test runs in the same process as the container's kernel, whose
	// host locks are OFD locks: they meet the POSIX locks of the process.
	l := syscall.Flock_t{Type: syscall.F_RDLCK, Whence: 0, Start: 50, Len: 1}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &l); err != nil || l.Type != syscall.F_WRLCK {
		t.Errorf("F_GETLK: %v %+v, want a write lock", err, l)
	}
	l = syscall.Flock_t{Type: syscall.F_RDLCK, Whence: 0}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &l); !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EACCES) {
		t.Errorf("F_SETLK: %v, want EAGAIN", err)
	}
	if err := syscall.Flock(int(g.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Errorf("flock: %v, want EWOULDBLOCK", err)
	}
	markFile(t, dir, "release1")
	// The record lock is gone, the flock lock not.
	deadline := time.Now().Add(10 * time.Second)
	for {
		l = syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0}
		if err := syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &l); err == nil && l.Type == syscall.F_UNLCK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("record lock still held: %+v", l)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := syscall.Flock(int(g.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Errorf("flock after release1: %v, want EWOULDBLOCK", err)
	}
	markFile(t, dir, "release2")
	holder()
	if err := syscall.Flock(int(g.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Errorf("flock after the holder: %v", err)
	}
	syscall.Flock(int(g.Fd()), syscall.LOCK_UN)
}
