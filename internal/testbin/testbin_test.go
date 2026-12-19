package testbin

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func archive(t *testing.T, hs ...tar.Header) *os.File {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range hs {
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(h.Name))
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			tw.Write([]byte(h.Name))
		}
	}
	tw.Close()
	gz.Close()
	f, err := os.CreateTemp(t.TempDir(), "a")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	f.Write(buf.Bytes())
	return f
}

func TestUntar(t *testing.T) {
	dir := t.TempDir()
	f := archive(t,
		tar.Header{Typeflag: tar.TypeDir, Name: "./", Mode: 0o755},
		tar.Header{Typeflag: tar.TypeDir, Name: "./bin/", Mode: 0o755},
		tar.Header{Typeflag: tar.TypeReg, Name: "./bin/hello", Mode: 0o755},
		tar.Header{Typeflag: tar.TypeReg, Name: "tests.json", Mode: 0o644},
	)
	if err := untar(f, dir); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "bin", "hello")); err != nil || string(b) != "./bin/hello" {
		t.Fatalf("%q %v", b, err)
	}
}

// Nothing goes outside the directory (names with .. are taken as from its
// root), and links are refused.
func TestUntarRefuses(t *testing.T) {
	for _, h := range []tar.Header{
		{Typeflag: tar.TypeReg, Name: "../x"},
		{Typeflag: tar.TypeReg, Name: "a/../../x"},
		{Typeflag: tar.TypeSymlink, Name: "l", Linkname: "/etc"},
		{Typeflag: tar.TypeLink, Name: "h", Linkname: "../x"},
	} {
		parent := t.TempDir()
		dir := filepath.Join(parent, "d")
		os.Mkdir(dir, 0o755)
		err := untar(archive(t, h), dir)
		if h.Typeflag != tar.TypeReg && err == nil {
			t.Errorf("%s: no error", h.Name)
		}
		if _, err := os.Lstat(filepath.Join(parent, "x")); err == nil {
			t.Errorf("%s: wrote outside", h.Name)
		}
	}
}

func TestTests(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "tests.json"), []byte(`[
 {"name": "a", "file": "bin/a", "args": ["1"], "stdin": "data/in", "rootfs": null, "type": "static", "stdout": "expected/a.out", "exit": 3, "seconds": 0.5},
 {"name": "b", "file": "bin/b", "args": [], "stdin": null, "rootfs": "rootfs/musl", "type": "dynamic", "stdout": "expected/b.out", "exit": 0}
]`), 0o644)
	tests, err := Tests(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(tests) != 2 || tests[0].Stdin != "data/in" || tests[0].Exit != 3 || tests[0].Rootfs != "" ||
		tests[1].Stdin != "" || tests[1].Rootfs != "rootfs/musl" || tests[1].Type != "dynamic" {
		t.Fatalf("%+v", tests)
	}
	os.WriteFile(filepath.Join(dir, "tests.json"), []byte(`[{"name": "a", "file": "../a", "stdout": "x"}]`), 0o644)
	if _, err := Tests(dir); err == nil || !strings.Contains(err.Error(), "not in the package") {
		t.Fatalf("got %v", err)
	}
}

func TestPinned(t *testing.T) {
	if !strings.HasPrefix(URL, "https://github.com/shibukawa/bacon-contrib/releases/download/testbin-") || len(SHA256) != 64 {
		t.Fatal(URL, SHA256)
	}
}
