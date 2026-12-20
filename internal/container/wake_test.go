package container

import (
	"archive/tar"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/kernel"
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

// TestFileLocks runs testdata/locks: POSIX, OFD and flock locks between
// the processes of a container, as on Linux.
func TestFileLocks(t *testing.T) {
	runGuestGo(t, "locks")
}

// TestFallocate runs testdata/falloc: the modes of fallocate.
func TestFallocate(t *testing.T) {
	runGuestGo(t, "falloc")
}

// TestReaper runs testdata/reaper: a subreaper takes its orphaned
// grandchildren, and a parent-death signal comes when the parent ends.
func TestReaper(t *testing.T) {
	runGuestGo(t, "reaper")
}

// TestRecvmmsg runs testdata/mmsg: recvmmsg takes several datagrams.
func TestRecvmmsg(t *testing.T) {
	runGuestGo(t, "mmsg")
}

// TestCgroupLimits runs testdata/cgroup in a container with limits: its
// cgroup shows them, and Go's runtime takes GOMAXPROCS from cpu.max.
func TestCgroupLimits(t *testing.T) {
	got := runGuestGoWith(t, "cgroup", func(s *Spec) {
		s.Limits = kernel.Limits{Memory: s.RAM, CPUQuota: 250000, CPUPeriod: 100000, Pids: 40}
	})
	const want = `GOMAXPROCS=3 cpu.max="250000 100000" memory.max="268435456" pids.max="40"` + "\n"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// runGuestGo builds the Go program in testdata/name for Linux, runs it alone
// in a container and expects it to print "ok".
func runGuestGo(t *testing.T, name string) {
	runGuest(t, guestImage(t, name), []string{"/" + name}, nil)
}

// runGuestGoWith runs testdata/name as runGuestGo does, with the spec
// changed by with, and returns its output if it succeeds.
func runGuestGoWith(t *testing.T, name string, with func(*Spec)) string {
	t.Helper()
	return guestOutput(t, guestImage(t, name), []string{"/" + name}, with)
}

type guest struct {
	store *image.Store
	im    *image.Image
}

// guestImage builds the Go program in testdata/name for Linux and makes an
// image of it.
func guestImage(t *testing.T, name string) guest {
	t.Helper()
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

	return guest{store, im}
}

// runGuest runs cmd in a container of its own, whose options change may
// change, and expects it to print "ok".
func runGuest(t *testing.T, g guest, cmd []string, change func(*Spec)) {
	t.Helper()
	if out := guestOutput(t, g, cmd, change); out != "ok\n" {
		t.Fatalf("output %q", out)
	}
}

// guestOutput is the output of cmd, which must succeed.
func guestOutput(t *testing.T, g guest, cmd []string, change func(*Spec)) string {
	t.Helper()
	code, out := guestExit(t, g, cmd, change)
	if code != 0 {
		t.Fatalf("exit code %d, output %q", code, out)
	}
	return out
}

// guestExit is the exit code and the output of cmd.
func guestExit(t *testing.T, g guest, cmd []string, change func(*Spec)) (int, string) {
	t.Helper()
	var out syncBuf
	spec := Spec{Image: g.im, Cmd: cmd, RAM: 256 << 20, MemFS: true, Stdout: &out, Stderr: &out}
	if os.Getenv("BACON_TEST_TRACE") != "" {
		spec.Trace = os.Stderr
	}
	if change != nil {
		change(&spec)
	}
	c, err := Create(g.store, testID(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Remove()
	defer c.Close()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() { done <- c.Wait() }()
	select {
	case code := <-done:
		return code, out.String()
	case <-time.After(guestLimit):
		t.Fatalf("still running after %v, output %q", guestLimit, out.String())
	}
	return 0, ""
}

// guestLimit is how long a test program may run before it counts as hung.
// The heavier ones (fastsys) take most of a minute on the windows-11-arm
// runner when it is busy.
const guestLimit = 3 * time.Minute
