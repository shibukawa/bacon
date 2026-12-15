package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/alias"
	"github.com/shibukawa/bacon/internal/dockercli"
)

// archive makes a package with a program in the form of this system.
func archive(t *testing.T) (name string, data []byte) {
	t.Helper()
	var b bytes.Buffer
	if runtime.GOOS == "windows" {
		z := zip.NewWriter(&b)
		w, _ := z.Create("bacon-docker.exe")
		w.Write([]byte("program"))
		z.Close()
		return "pkg.zip", b.Bytes()
	}
	gz := gzip.NewWriter(&b)
	w := tar.NewWriter(gz)
	w.WriteHeader(&tar.Header{Name: "bacon-docker", Typeflag: tar.TypeReg, Mode: 0o755, Size: 7})
	w.Write([]byte("program"))
	w.Close()
	gz.Close()
	return "pkg.tar.gz", b.Bytes()
}

// same reports whether two paths name one file; a directory for temporary
// files may be written in a short and in a long form.
func same(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

func TestDockerFeature(t *testing.T) {
	root := t.TempDir()
	// Neither the Path of the user nor ~/.local/bin.
	bin := filepath.Join(root, "bin")
	os.MkdirAll(bin, 0o755)
	t.Setenv("PATH", bin)
	bacon := filepath.Join(root, "bacon"+exeSuffix())
	os.WriteFile(bacon, []byte("bacon"), 0o755)
	f := &dockerFeature{name: &alias.Name{Target: bacon, Dir: bin, Key: fmt.Sprintf(`Software\bacon-test-feature-%d`, os.Getpid())}}
	state := func(want, detail string) {
		t.Helper()
		if s := f.Status(); s.Name != "docker" || s.State != want || !strings.Contains(s.Detail, detail) {
			t.Errorf("status %s %q, want %s with %q", s.State, s.Detail, want, detail)
		}
	}
	ctx := context.Background()
	state("off", "")
	if err := f.Set(ctx, true); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" { // there the directory is on the Path of the test key
		state("on", "docker is ")
	}
	if !f.name.Status().Made {
		t.Error("no name")
	}
	if err := f.Set(ctx, false); err != nil {
		t.Fatal(err)
	}
	state("off", "")
	if b, _ := os.ReadFile(bacon); string(b) != "bacon" {
		t.Error("bacon was touched")
	}
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// TestFindDocker checks where bacon finds its docker CLI: in BACON_HOME
// (bacon install docker-cli), or on PATH.
func TestFindDocker(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	os.MkdirAll(bin, 0o755)
	t.Setenv("PATH", bin)
	if got := findDocker(root); got != "" {
		t.Skipf("this machine has a docker CLI for bacon beside the test: %s", got)
	}
	name, data := archive(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(data) }))
	defer srv.Close()
	hash := sha256.Sum256(data)
	inst := &dockercli.Installer{Dir: dockerDir(root), URL: srv.URL + "/", Package: &dockercli.Package{File: name, SHA256: hex.EncodeToString(hash[:])}}
	if err := inst.Install(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := findDocker(root); !same(got, inst.Command()) {
		t.Errorf("found %q, want %q", got, inst.Command())
	}
	inst.Remove()
	prog := filepath.Join(bin, filepath.Base(inst.Command()))
	os.WriteFile(prog, []byte("from an installer"), 0o755)
	if got := findDocker(root); !same(got, prog) {
		t.Errorf("found %q, want %q", got, prog)
	}
}
