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
	// Neither the Path of the user nor ~/.local/bin, and no bacon-docker of
	// this machine.
	bin := filepath.Join(root, "bin")
	os.MkdirAll(bin, 0o755)
	t.Setenv("PATH", bin)
	f := &dockerFeature{root: root, engine: defaultEngine, dir: bin, key: fmt.Sprintf(`Software\bacon-test-feature-%d`, os.Getpid())}
	state := func(want, detail string) {
		t.Helper()
		if s := f.Status(); s.Name != "docker" || s.State != want || !strings.Contains(s.Detail, detail) {
			t.Errorf("status %s %q, want %s with %q", s.State, s.Detail, want, detail)
		}
	}
	ctx := context.Background()

	// Without bacon-docker there is nothing to name, and nothing is fetched.
	state("off", "bacon docker install")
	if err := f.Set(ctx, true); err == nil || !strings.Contains(err.Error(), "bacon docker install") {
		t.Error("turning on without bacon-docker:", err)
	}
	if err := f.Set(ctx, false); err != nil {
		t.Error(err)
	}

	// What "bacon docker install" does, from a server of the test.
	name, data := archive(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(data) }))
	defer srv.Close()
	hash := sha256.Sum256(data)
	inst := &dockercli.Installer{Dir: dockerDir(root), URL: srv.URL + "/", Package: &dockercli.Package{File: name, SHA256: hex.EncodeToString(hash[:])}}
	if err := inst.Install(ctx); err != nil {
		t.Fatal(err)
	}
	link := &dockercli.Link{Command: inst.Command(), Dir: f.dir, Key: f.key}
	if err := link.Publish(); err != nil {
		t.Fatal(err)
	}
	if got := findDocker(root); !same(got, inst.Command()) {
		t.Errorf("found %q, want %q", got, inst.Command())
	}
	state("off", "")

	if err := f.Set(ctx, true); err != nil {
		t.Fatal(err)
	}
	state("on", "docker is ")
	if b, _ := os.ReadFile(link.Status().Path); string(b) != "program" {
		t.Error("the name does not lead to the program")
	}
	f.engine = "tcp://127.0.0.1:9999"
	state("on", "DOCKER_HOST=tcp://127.0.0.1:9999")
	f.engine = defaultEngine

	// Off: only the name goes.
	if err := f.Set(ctx, false); err != nil {
		t.Fatal(err)
	}
	state("off", "")
	if _, err := os.Stat(inst.Command()); err != nil {
		t.Error("the program went with the name:", err)
	}
	if _, err := os.Lstat(link.Status().Path); err == nil {
		t.Error("the name is still there")
	}

	// A bacon-docker that an installer put on PATH, outside of BACON_HOME.
	link.Unpublish()
	inst.Remove()
	state("off", "bacon docker install")
	prog := filepath.Join(bin, filepath.Base(inst.Command()))
	os.WriteFile(prog, []byte("from an installer"), 0o755)
	if got := findDocker(root); !same(got, prog) {
		t.Fatalf("found %q, want %q", got, prog)
	}
	if err := f.Set(ctx, true); err != nil {
		t.Fatal(err)
	}
	if l, _ := f.link(); !l.Status().Made {
		t.Error("no name for the bacon-docker of an installer")
	}
	if err := f.Set(ctx, false); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(prog); string(b) != "from an installer" {
		t.Error("the program of the installer was touched")
	}
}
