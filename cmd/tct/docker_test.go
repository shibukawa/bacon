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

	"github.com/shibukawa/tct/internal/dockercli"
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

func TestDockerFeature(t *testing.T) {
	name, data := archive(t)
	downloads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads++
		w.Write(data)
	}))
	defer srv.Close()
	hash := sha256.Sum256(data)
	root := t.TempDir()
	f := newDockerFeature(root, defaultEngine)
	f.inst.URL, f.inst.Release = srv.URL+"/", dockercli.Release
	f.inst.Package = &dockercli.Package{File: name, SHA256: "00"}
	// Neither the Path of the user nor ~/.local/bin.
	bin := filepath.Join(root, "bin")
	f.link.Dir, f.link.Key = bin, fmt.Sprintf(`Software\tct-test-feature-%d`, os.Getpid())
	t.Setenv("PATH", bin)
	state := func(want, detail string) {
		t.Helper()
		if s := f.Status(); s.Name != "docker" || s.State != want || !strings.Contains(s.Detail, detail) {
			t.Errorf("status %s %q, want %s with %q", s.State, s.Detail, want, detail)
		}
	}
	ctx := context.Background()
	state("off", "")

	// A download that is not the file of the release: nothing is installed.
	if err := f.Set(ctx, true); err == nil || !strings.Contains(err.Error(), "not the file of the release") {
		t.Error("a wrong file:", err)
	}
	state("off", "")

	f.inst.Package.SHA256 = hex.EncodeToString(hash[:])
	if err := f.Set(ctx, true); err != nil {
		t.Fatal(err)
	}
	state("on", "docker is ")
	if b, _ := os.ReadFile(f.link.Status().Path); string(b) != "program" {
		t.Error("the link is not the program")
	}
	// On already: no second download.
	if err := f.Set(ctx, true); err != nil || downloads != 2 {
		t.Error(err, downloads)
	}

	f.engine = "tcp://127.0.0.1:9999"
	state("on", "DOCKER_HOST=tcp://127.0.0.1:9999")
	f.engine = defaultEngine

	// The command goes away under the link.
	os.Remove(f.inst.Command())
	if runtime.GOOS != "windows" { // there, the link is the same file and keeps it
		state("off", "")
	}

	if err := f.Set(ctx, false); err != nil {
		t.Fatal(err)
	}
	state("off", "")
	if _, err := os.Stat(f.inst.Dir); err == nil {
		t.Error("the download is still there")
	}
	if err := f.Set(ctx, false); err != nil {
		t.Error("turning off twice:", err)
	}
}
