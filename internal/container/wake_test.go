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
	if out := runGuestGoWith(t, name, nil); out != "ok\n" {
		t.Fatalf("output %q", out)
	}
}

// runGuestGoWith runs testdata/name as runGuestGo does, with the spec
// changed by with, and returns its output if it succeeds.
func runGuestGoWith(t *testing.T, name string, with func(*Spec)) string {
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

	var out syncBuf
	spec := Spec{Image: im, Cmd: []string{"/" + name}, RAM: 256 << 20, MemFS: true, Stdout: &out, Stderr: &out}
	if with != nil {
		with(&spec)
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
	if code := c.Wait(); code != 0 {
		t.Fatalf("exit code %d, output %q", code, out.String())
	}
	return out.String()
}
