//go:build windows

package shim

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/shibukawa/tct/internal/container"
	"github.com/shibukawa/tct/internal/image"
)

// TestRealContainers runs two containers on the hypervisor at the same time,
// which is impossible in one process.
func TestRealContainers(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "cat")
	cmd := exec.Command("go", "build", "-o", exe, ".")
	cmd.Dir = filepath.Join("..", "..", "testdata", "cat")
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot build test binary: %v\n%s", err, out)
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
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "cat", Mode: 0o755, Size: int64(len(bin))}); err != nil {
			return err
		}
		tw.Write(bin)
		return tw.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
	im.Config.RootFS.DiffIDs = []string{diff}

	t.Setenv(roleEnv, "real")
	type ctr struct {
		s     *Shim
		p     *Process
		stdin *io.PipeWriter
		out   bytes.Buffer
	}
	var cs [2]ctr
	for i := range cs {
		c := &cs[i]
		id := strings.Repeat(string(rune('a'+i)), 64)
		if c.s, err = Launch(store.Root, id, Label{}); err != nil {
			t.Fatal(err)
		}
		defer c.s.Close()
		r, w := io.Pipe()
		defer r.Close()
		c.stdin = w
		c.p, err = c.s.Start(container.Spec{Image: im, Cmd: []string{"/cat", id[:1]}, RAM: 256 << 20, Stdin: r, Stdout: &c.out, Stderr: &c.out}, false)
		if err != nil {
			if i == 0 && strings.Contains(err.Error(), "WHv") {
				t.Skip("no hypervisor: ", err)
			}
			t.Fatal(err)
		}
	}
	for i := range cs {
		c := &cs[i]
		io.WriteString(c.stdin, "both run\n")
		var out bytes.Buffer
		e, err := c.s.Exec(container.ExecSpec{Argv: []string{"/cat", "x", "y"}, Stdout: &out, Stderr: &out})
		if err != nil {
			t.Fatal(err)
		}
		if code := result(t, e); code != 3 || out.String() != "[x y]\n" {
			t.Errorf("exec: %d %q", code, out.String())
		}
	}
	for i := range cs {
		c := &cs[i]
		c.stdin.Close()
		if code := result(t, c.p); code != 2 || c.out.String() != "["+string(rune('a'+i))+"]\nboth run\n" {
			t.Errorf("container %d: %d %q", i, code, c.out.String())
		}
	}
}
