//go:build darwin || linux

package container

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// Locks against host programs, which use fcntl and flock too. (On Windows
// the locks of containers do not meet those of Windows programs.)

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
