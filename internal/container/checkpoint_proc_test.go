package container

import (
	"archive/tar"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/whptest"
)

// TestCheckpointProcessState checkpoints testdata/ckproc, which keeps a
// seccomp filter, a pidfd, ITIMER_VIRTUAL, a CPU-clock timer, a
// parent-death signal, the subreaper flag and a CPU affinity, and checks
// them all the time: the copy must go on counting with all of them.
func TestCheckpointProcessState(t *testing.T) {
	whptest.Need(t)
	if runtime.GOARCH != "arm64" {
		t.Skip("an arm64 program") // its seccomp filter checks arm64 numbers
	}
	const name = "ckproc"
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
	diff, _, err := store.AddLayer(func(w io.Writer) error {
		tw := tar.NewWriter(w)
		for _, h := range []*tar.Header{
			{Typeflag: tar.TypeDir, Name: "tmp/", Mode: 0o1777},
			{Typeflag: tar.TypeReg, Name: name, Mode: 0o755, Size: int64(len(bin))},
		} {
			if err := tw.WriteHeader(h); err != nil {
				return err
			}
		}
		if _, err := tw.Write(bin); err != nil {
			return err
		}
		return tw.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
	im := &image.Image{}
	im.Config.RootFS.DiffIDs = []string{diff}

	var out1, out2 syncBuf
	spec := Spec{Image: im, Cmd: []string{"/" + name}, RAM: 256 << 20, MemFS: true, Stdout: &out1, Stderr: &out1}
	c, err := Create(store, testID(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Remove()
	if err := c.Start(); err != nil {
		c.Close()
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	nid := testID()
	ck, err := checkpointCopy(c, store, nid)
	if err != nil {
		c.Close()
		t.Fatal(err)
	}
	before := counter(t, c)
	c.Close()
	if before < 2 || strings.Contains(out1.String(), "bad") {
		t.Fatalf("the program counted to %d: %q", before, out1.String())
	}

	spec.Stdout, spec.Stderr = &out2, &out2
	r, err := Restore(store, nid, spec, ckFile(store, nid, ck))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Remove()
	defer r.Close()
	// Some steps, however long a busy machine takes to begin with them.
	start := time.Now()
	var after int
	var o string
	for {
		after, o = counter(t, r), out2.String()
		if after >= before+5 && strings.Count(o, "\n") >= 5 || strings.Contains(o, "bad") || time.Since(start) > 40*time.Second {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Logf("the copy went from %d to %d in %v", before, after, time.Since(start).Round(time.Millisecond))
	if after < before+5 || strings.Contains(o, "bad") {
		// Where its threads are: in the guest, waiting for a VP, blocked.
		buf := make([]byte, 1<<20)
		t.Logf("%s", buf[:runtime.Stack(buf, true)])
		t.Fatalf("the copy did not go on from %d (now %d): %q", before, after, o)
	}
}
