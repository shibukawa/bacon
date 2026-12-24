package container

import (
	"runtime"
	"testing"
	"time"
	"weak"

	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/vfs"
)

// TestReleaseFreesKernel runs a container with sound, whose PulseAudio socket
// is a file of the root file system, as are the mount points of /proc, /dev
// and /sys: after Release nothing of them keeps the kernel, which holds all
// the memory of the run (tmpfs, processes), while the files stay.
func TestReleaseFreesKernel(t *testing.T) {
	g := guestImage(t, "hello")
	spec := Spec{Image: g.im, Cmd: []string{"/hello"}, RAM: 256 << 20, Audio: kernel.AudioOutput, Stdout: &syncBuf{}, Stderr: &syncBuf{}}
	c, err := Create(g.store, testID(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Remove()
	defer c.Close()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if code := c.Wait(); code != 3 { // hello's own
		t.Fatalf("exit code %d", code)
	}
	k := weak.Make(c.K)
	c.Release()
	deadline := time.Now().Add(10 * time.Second)
	for k.Value() != nil {
		if time.Now().After(deadline) {
			t.Fatal("the kernel of the stopped container is still reachable")
		}
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	if c.Root.Child("proc") == nil || c.Root.Child("proc").Mounted != nil {
		t.Error("/proc should stay as a directory with nothing mounted on it")
	}
	w := vfs.Walker{Root: c.Root}
	if n, err := w.Lookup(c.Root, kernel.PulseSocket, false); err != nil || n.Socket != nil {
		t.Errorf("%s should stay as a file without its socket", kernel.PulseSocket)
	}
	// It starts again on the same files.
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if code := c.Wait(); code != 3 {
		t.Fatalf("second run: exit code %d", code)
	}
}
