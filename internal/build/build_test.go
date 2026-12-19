package build

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/moby/buildkit/solver/errdefs"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/vfs"
)

// These builds use no base image and no RUN, so they need neither a network
// nor the hypervisor.

func newTestEngine(t *testing.T) *Engine {
	t.Helper()
	s, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewEngine(s)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, data := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		// Windows files have no execute bit and come out as 0755; elsewhere
		// the mode is kept. 0755 gives the same images on every host.
		if err := os.WriteFile(p, []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// list returns the files of an image as "path" -> "mode uid:gid contents".
func list(t *testing.T, e *Engine, im *image.Image) map[string]string {
	t.Helper()
	tr, err := e.openTree(&ref{layers: im.Config.RootFS.DiffIDs}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.close()
	out := map[string]string{}
	var walk func(n *vfs.Inode, p string)
	walk = func(n *vfs.Inode, p string) {
		for _, name := range n.Names() {
			c := n.Child(name)
			q := p + "/" + name
			if c.IsDir() {
				walk(c, q)
				continue
			}
			b, err := io.ReadAll(io.NewSectionReader(c.Data, 0, c.Size()))
			if err != nil {
				t.Fatal(err)
			}
			out[q] = fmt.Sprintf("%o %d:%d %s", c.Mode&0o7777, c.UID, c.GID, b)
		}
	}
	walk(tr.root, "")
	return out
}

func expect(t *testing.T, got map[string]string, want map[string]string) {
	t.Helper()
	for p, v := range want {
		if got[p] != v {
			t.Errorf("%s: got %q, want %q", p, got[p], v)
		}
	}
	for p, v := range got {
		if _, ok := want[p]; !ok {
			t.Errorf("unexpected %s: %q", p, v)
		}
	}
}

func TestBuildCopy(t *testing.T) {
	e := newTestEngine(t)
	dir := t.TempDir()
	var tgz bytes.Buffer
	gz := gzip.NewWriter(&tgz)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "in/arc.txt", Mode: 0o600, Uid: 7, Gid: 8, Size: 3})
	tw.Write([]byte("arc"))
	tw.Close()
	gz.Close()
	writeFiles(t, dir, map[string]string{
		"d/1": "one", "d/e/2": "two", "d/skip.log": "log", "passwd": "app:x:5:6::/:\n", "a.tgz": tgz.String(),
		".dockerignore": "**/*.log\n",
		"Dockerfile": `FROM scratch AS base
COPY passwd /etc/passwd
COPY d /dir
COPY d /slash/
COPY d/1 /file
COPY d/1 d/e/2 /many/
COPY d/* /wild/
COPY --chown=app d/1 /own
COPY --chown=1:2 --chmod=4755 d/1 /ids
ADD a.tgz /un
COPY a.tgz /keep/
FROM scratch
COPY --from=base /dir/e /un /own /out/
COPY --from=base --exclude=1 /dir /ex
COPY --from=base /ids /out/own
WORKDIR /w
ENV A=b
CMD ["x"]
`})
	im, err := e.Build(context.Background(), Options{ContextDir: dir, Tags: []string{"copy:1"}, Target: "base"})
	if err != nil {
		t.Fatal(err)
	}
	got := list(t, e, im)
	if a := got["/keep/a.tgz"]; !strings.HasPrefix(a, "755 0:0 ") {
		t.Errorf("archive: %.20q", a)
	}
	delete(got, "/keep/a.tgz")
	expect(t, got, map[string]string{
		"/etc/passwd": "755 0:0 app:x:5:6::/:\n",
		"/dir/1":      "755 0:0 one", "/dir/e/2": "755 0:0 two",
		"/slash/1": "755 0:0 one", "/slash/e/2": "755 0:0 two",
		"/file": "755 0:0 one", "/many/1": "755 0:0 one", "/many/2": "755 0:0 two",
		"/wild/1": "755 0:0 one", "/wild/2": "755 0:0 two",
		"/own": "755 5:6 one", "/ids": "4755 1:2 one", "/un/in/arc.txt": "600 7:8 arc",
	})

	im, err = e.Build(context.Background(), Options{ContextDir: dir, Tags: []string{"copy:2"}})
	if err != nil {
		t.Fatal(err)
	}
	expect(t, list(t, e, im), map[string]string{
		"/out/2": "755 0:0 two", "/out/in/arc.txt": "600 7:8 arc", "/out/own": "4755 1:2 one", "/ex/e/2": "755 0:0 two",
	})
	c := im.Config.Config
	if c.WorkingDir != "/w" || len(c.Cmd) != 1 || c.Cmd[0] != "x" || !slices.Contains(c.Env, "A=b") {
		t.Errorf("config: %+v", c)
	}
	if got, err := e.Store.Lookup("copy:2"); err != nil || got.ID != im.ID {
		t.Errorf("lookup: %v, %v", got, err)
	}
}

func TestBuildCache(t *testing.T) {
	e := newTestEngine(t)
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"a": "a", "b": "b", "Dockerfile": "FROM scratch\nCOPY a /a\nCOPY b /b\n"})
	build := func() (string, *image.Image) {
		t.Helper()
		var out bytes.Buffer
		im, err := e.Build(context.Background(), Options{ContextDir: dir, Tags: []string{"c"}, Progress: &out})
		if err != nil {
			t.Fatal(err)
		}
		return out.String(), im
	}
	if out, _ := build(); strings.Contains(out, "CACHED") {
		t.Errorf("first build: %s", out)
	}
	// Other files and times do not matter, contents do.
	writeFiles(t, dir, map[string]string{"a": "a", "unrelated": "x"})
	if out, _ := build(); strings.Count(out, "CACHED") != 2 {
		t.Errorf("second build: %s", out)
	}
	writeFiles(t, dir, map[string]string{"b": "changed"})
	out, im := build()
	if strings.Count(out, "CACHED") != 1 {
		t.Errorf("third build: %s", out)
	}

	// Prune keeps what the image needs and drops the rest.
	if _, freed, err := e.Prune(true); err != nil || freed == 0 {
		t.Errorf("prune: %d, %v", freed, err)
	}
	expect(t, list(t, e, im), map[string]string{"/a": "755 0:0 a", "/b": "755 0:0 changed"})
	if out, _ := build(); strings.Contains(out, "CACHED") {
		t.Errorf("after prune: %s", out)
	}
}

func TestBuildErrors(t *testing.T) {
	e := newTestEngine(t)
	dir := t.TempDir()
	for dockerfile, want := range map[string]string{
		"FROM scratch\nCOPY missing /x\n":                        `"/missing": not found`,
		"# syntax=example.com/other:1\nFROM scratch\n":           "is not supported",
		"FROM scratch\nBOGUS\n":                                  "unknown instruction",
		"FROM --platform=linux/s390x scratch\nCOPY Dockerfile /": "",
	} {
		writeFiles(t, dir, map[string]string{"Dockerfile": dockerfile})
		_, err := e.Build(context.Background(), Options{ContextDir: dir})
		if want == "" {
			continue // only must not hang or crash
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", dockerfile, err)
		}
		if strings.Contains(dockerfile, "missing") {
			var src *errdefs.SourceError
			if !errors.As(err, &src) {
				t.Errorf("no source position in %v", err)
			}
		}
	}
}

// TestTarContext covers docker's classic API, where the context is a tar with
// Linux metadata, and files larger than the transfer window.
func TestTarContext(t *testing.T) {
	e := newTestEngine(t)
	big := bytes.Repeat([]byte("0123456789abcdef"), (transferWindow+1<<20)/16)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(h tar.Header, data []byte) {
		h.Size = int64(len(data))
		if h.Mode == 0 {
			h.Mode = 0o640
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		tw.Write(data)
	}
	add(tar.Header{Name: "Dockerfile"}, []byte("FROM scratch\nCOPY . /\n"))
	add(tar.Header{Name: ".dockerignore"}, []byte("Dockerfile\n.dockerignore\n"))
	for i := range 300 {
		add(tar.Header{Name: fmt.Sprintf("many/%03d", i), Uid: 9}, []byte(fmt.Sprint(i)))
	}
	add(tar.Header{Name: "big", Mode: 0o755}, big)
	add(tar.Header{Name: "empty"}, nil)
	add(tar.Header{Name: "hard", Typeflag: tar.TypeLink, Linkname: "empty"}, nil)
	tw.Close()
	im, err := e.Build(context.Background(), Options{ContextTar: &buf})
	if err != nil {
		t.Fatal(err)
	}
	got := list(t, e, im)
	want := map[string]string{"/empty": "640 0:0 ", "/hard": "640 0:0 ", "/big": "755 0:0 " + string(big)}
	for i := range 300 {
		want[fmt.Sprintf("/many/%03d", i)] = fmt.Sprintf("640 0:0 %d", i)
	}
	if len(got) != len(want) {
		t.Errorf("%d files, want %d", len(got), len(want))
	}
	for p, v := range want {
		if got[p] != v {
			t.Errorf("%s differs (%d bytes, want %d)", p, len(got[p]), len(v))
		}
	}
	if ents, _ := os.ReadDir(filepath.Join(e.Store.Root, "tmp")); len(ents) > 0 {
		t.Errorf("leftover temporary files: %v", ents)
	}
}

// What a build cannot follow must be said in its output.
func TestBuildWarnings(t *testing.T) {
	e := newTestEngine(t)
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"Dockerfile": "# syntax=docker/dockerfile:1-labs\nFROM scratch\nCOPY Dockerfile /\n"})
	var out bytes.Buffer
	if _, err := e.Build(context.Background(), Options{ContextDir: dir, CacheFrom: []string{"reg.lan/cache", "reg.lan/cache"}, Progress: &out}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"WARNING: --cache-from reg.lan/cache was ignored", "WARNING: the experimental features of docker/dockerfile:1-labs"} {
		if strings.Count(out.String(), want) != 1 {
			t.Errorf("want %q once in:\n%s", want, out.String())
		}
	}
}
