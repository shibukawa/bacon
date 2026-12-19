package container

import (
	"archive/tar"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/whptest"
)

// TestStaleWake runs testdata/wake: a wake-up left over from a signal must
// not end a later sleep or futex wait. `sh -c '/bin/true; exec sleep 3'`
// ended at once because of the SIGCHLD of /bin/true.
func TestStaleWake(t *testing.T) {
	runGuestGo(t, "wake")
}

// TestFutexCOW runs testdata/futexcow: a wake-up of a futex without
// FUTEX_PRIVATE_FLAG must not be lost when the store before it copies the
// futex's copy-on-write page (as after fork).
func TestFutexCOW(t *testing.T) {
	runGuestGo(t, "futexcow")
}

// runGuestGo builds the Go program in testdata/name for Linux, runs it alone
// in a container and expects it to print "ok". opts change the container's
// spec.
func runGuestGo(t *testing.T, name string, opts ...func(*Spec)) {
	store, im := guestGoImage(t, name)
	var out syncBuf
	spec := Spec{Image: im, Cmd: []string{"/" + name}, RAM: 256 << 20, MemFS: true, Stdout: &out, Stderr: &out}
	for _, o := range opts {
		o(&spec)
	}
	c, err := Create(store, testID(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Remove()
	defer c.Close()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if code := c.Wait(); code != 0 || out.String() != "ok\n" {
		t.Fatalf("exit code %d, output %q", code, out.String())
	}
}

// runGuestGoWith is runGuestGo with one change to the container's spec.
func runGuestGoWith(t *testing.T, name string, edit func(*Spec)) {
	if edit == nil {
		runGuestGo(t, name)
		return
	}
	runGuestGo(t, name, edit)
}

// guestGoImage builds the Go program in testdata/name for Linux into an
// image of its own, as /name.
func guestGoImage(t *testing.T, name string) (*image.Store, *image.Image) {
	whptest.Need(t)
	exe := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("go", "build", "-o", exe, ".")
	cmd.Dir = filepath.Join("..", "..", "testdata", name)
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cannot build test binary: %v\n%s", err, out)
	}
	bin, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	store, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	im := &image.Image{}
	diff, _, err := store.AddLayer(func(w io.Writer) error {
		tw := tar.NewWriter(w)
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o755, Size: int64(len(bin))}); err != nil {
			return err
		}
		if _, err := tw.Write(bin); err != nil {
			return err
		}
		return tw.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
	im.Config.RootFS.DiffIDs = []string{diff}
	return store, im
}

// TestProcAuxv runs testdata/auxv: /proc/self/auxv is the auxiliary vector
// the program started with (golang.org/x/sys/cpu reads it for HWCAP).
func TestProcAuxv(t *testing.T) {
	runGuestGo(t, "auxv")
}
