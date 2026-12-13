//go:build windows

package shim

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shibukawa/tct/internal/container"
	"github.com/shibukawa/tct/internal/image"
)

// realImage returns an image with the program testdata/prog and other files.
func realImage(t *testing.T, prog string, files ...tar.Header) (*image.Store, *image.Image) {
	t.Helper()
	exe := filepath.Join(t.TempDir(), prog)
	cmd := exec.Command("go", "build", "-o", exe, ".")
	cmd.Dir = filepath.Join("..", "..", "testdata", prog)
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
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: prog, Mode: 0o755, Size: int64(len(bin))}); err != nil {
			return err
		}
		tw.Write(bin)
		for _, h := range files {
			// Regular files contain their name.
			if h.Typeflag == tar.TypeReg {
				h.Size = int64(len(h.Name))
			}
			if err := tw.WriteHeader(&h); err != nil {
				return err
			}
			if h.Typeflag == tar.TypeReg {
				io.WriteString(tw, h.Name)
			}
		}
		return tw.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
	im.Config.RootFS.DiffIDs = []string{diff}
	return store, im
}

// TestRealContainers runs two containers on the hypervisor at the same time,
// which is impossible in one process.
func TestRealContainers(t *testing.T) {
	store, im := realImage(t, "cat")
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
		var err error
		if c.s, err = Launch(store.Root, id, false, Label{}); err != nil {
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

// TestRestartKeepsFiles stops and starts a container: all changes to its
// files must survive, unless they are in memory (Spec.MemFS). In a third case
// each run is in a new process, as after a restart of the server.
func TestRestartKeepsFiles(t *testing.T) {
	var files []tar.Header
	for _, name := range []string{"img/", "img/deldir/", "img/deldir/x", "img/delete", "img/dir/", "img/dir/x", "img/edit", "img/link", "img/meta", "img/rename"} {
		h := tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, ModTime: time.Unix(1e9, 0)}
		if strings.HasSuffix(name, "/") {
			h.Typeflag, h.Mode = tar.TypeDir, 0o755
		}
		files = append(files, h)
	}
	store, im := realImage(t, "keepfs", files...)
	const changed = `/img 40755 0:0 links=3 ""
/img/edit 100644 0:0 links=1 "img/edit+more"
/img/link 100644 0:0 links=2 "img/link"
/img/linked 100644 0:0 links=2 "img/link"
/img/meta 104750 12:34 links=1 "img/meta" user.note="a\x00b"
/img/moved 40755 0:0 links=2 ""
/img/moved/x 100644 0:0 links=1 "img/dir/x"
/img/renamed 100644 0:0 links=1 "img/rename"
/new 40755 0:0 links=3 ""
/new/Case 100644 0:0 links=1 "upper"
/new/case 100644 0:0 links=1 "lower"
/new/fifo 10600 0:0 links=1 ""
/new/file 100640 0:0 links=2 "one"
/new/sub 42710 5:6 links=2 "" user.dir="d"
/new/sub/hard 100640 0:0 links=2 "one"
/new/sub/soft 120777 0:0 links=1 "../file"
/new/target 100644 0:0 links=1 "replaces"
`
	mtime := regexp.MustCompile(` mtime=\d+\n`)

	t.Setenv(roleEnv, "real")
	for _, mode := range []string{"Disk", "MemFS", "NewProcess"} {
		t.Run(mode, func(t *testing.T) {
			mem, renew := mode == "MemFS", mode == "NewProcess"
			id := strings.Repeat("a", 64)
			launch := func() *Shim {
				t.Helper()
				s, err := Launch(store.Root, id, renew, Label{})
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			s := launch()
			defer func() {
				s.Close()
				if _, err := os.Stat(containerDir(store.Root, id)); !os.IsNotExist(err) {
					t.Error("files left:", err)
				}
			}()
			start := func(stdout io.Writer, argv ...string) *Process {
				t.Helper()
				if renew {
					// The next one has to wait for the end of this one.
					go s.Leave()
					s = launch()
				}
				p, err := s.Start(container.Spec{Image: im, Cmd: append([]string{"/keepfs"}, argv...), RAM: 256 << 20, MemFS: mem, Stdout: stdout, Stderr: stdout}, false)
				if err != nil {
					if strings.Contains(err.Error(), "WHv") {
						t.Skip("no hypervisor: ", err)
					}
					t.Fatal(err)
				}
				return p
			}
			run := func(argv ...string) string {
				t.Helper()
				var out bytes.Buffer
				if code := result(t, start(&out, argv...)); code != 0 {
					t.Fatalf("%v: exit code %d: %s", argv, code, out.String())
				}
				return out.String()
			}

			image := run("list")
			was := run("change")
			if got := mtime.ReplaceAllString(was, "\n"); got != changed {
				t.Fatalf("after the changes:\n%s\nwant:\n%s", got, changed)
			}
			if !strings.Contains(was, `/new/file 100640 0:0 links=2 "one" mtime=1234567890123456789`) {
				t.Errorf("modification time not set:\n%s", was)
			}
			want := was
			if mem {
				// Unpacking the image again sets new times for directories.
				want = mtime.ReplaceAllString(image, "\n")
			}
			for i := range 2 {
				got := run("list")
				if mem {
					got = mtime.ReplaceAllString(got, "\n")
				}
				if got != want {
					t.Fatalf("restart %d:\n%s\nwant:\n%s", i+1, got, want)
				}
			}

			// New files must not take the place of the old ones, also when
			// the container is killed.
			out := &readyWriter{ready: make(chan struct{})}
			p := start(out, "wait", "/img/late")
			waitFor(t, "the container", out.ready)
			if !renew { // else it runs until the server ends
				s.Kill()
				result(t, p)
			}
			got := run("list")
			if late := strings.Contains(got, `/img/late 100644 0:0 links=1 "late"`); late == mem {
				t.Errorf("after a kill:\n%s", got)
			}
			if !mem && !strings.HasSuffix(got, was[strings.Index(was, "/new "):]) {
				t.Errorf("after a kill:\n%s\nwant:\n%s", got, was)
			}
		})
	}
}

// readyWriter closes ready at the first write.
type readyWriter struct {
	once  sync.Once
	ready chan struct{}
}

func (w *readyWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.ready) })
	return len(p), nil
}
