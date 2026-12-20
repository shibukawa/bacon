//go:build darwin || linux || windows

package container

import (
	"os"
	"os/exec"
	"path/filepath"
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
