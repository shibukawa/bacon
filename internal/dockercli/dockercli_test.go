package dockercli

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type entry struct{ name, data string }

func zipped(t *testing.T, files ...entry) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for _, f := range files {
		w, err := z.Create(f.name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(f.data))
	}
	z.Close()
	return b.Bytes()
}

func tarred(t *testing.T, link string, files ...entry) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	w := tar.NewWriter(gz)
	w.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755})
	for _, f := range files {
		w.WriteHeader(&tar.Header{Name: f.name, Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(f.data))})
		w.Write([]byte(f.data))
	}
	if link != "" {
		w.WriteHeader(&tar.Header{Name: link, Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	}
	w.Close()
	gz.Close()
	return b.Bytes()
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func TestPackages(t *testing.T) {
	for platform, p := range packages {
		if !strings.HasPrefix(p.File, Release+"-") || len(p.SHA256) != 64 || strings.ToLower(p.SHA256) != p.SHA256 {
			t.Errorf("%s: %+v", platform, p)
		}
	}
	if !strings.HasPrefix(URL, "https://github.com/shibukawa/bacon-contrib/releases/download/docker-") {
		t.Error(URL)
	}
}

func TestInstall(t *testing.T) {
	prog := "bacon-docker" + exe()
	good := []entry{{prog, "the program"}, {"cli-plugins/docker-compose" + exe(), "a plugin"}, {"licenses/NOTICE.txt", "notice"}}
	files := map[string][]byte{
		"good.zip":      zipped(t, good...),
		"good.tar.gz":   tarred(t, "", append(good, entry{"./licenses/more.txt", "more"})...),
		"newer.zip":     zipped(t, entry{prog, "a newer program"}),
		"empty.zip":     zipped(t, entry{"other", "x"}),
		"escape.zip":    zipped(t, entry{prog, "p"}, entry{"../../outside.txt", "x"}),
		"absolute.zip":  zipped(t, entry{prog, "p"}, entry{"/abs/outside.txt", "x"}),
		"link.tar.gz":   tarred(t, "cli-plugins/evil", good...),
		"broken.tar.gz": []byte("not an archive"),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := files[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	defer srv.Close()
	root := t.TempDir()
	i := &Installer{Dir: filepath.Join(root, "home", "docker-cli"), URL: srv.URL + "/", Release: "docker-1-1"}
	install := func(file, hash string) error {
		i.Package = &Package{File: file, SHA256: hash}
		return i.Install(context.Background())
	}
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(i.Dir, name))
		return string(b)
	}
	if i.Installed() != "" {
		t.Fatal("installed out of nothing")
	}

	// What is not the file of the release, or would write elsewhere, changes nothing.
	for file, why := range map[string]string{
		"good.zip": "not the file of the release", "missing.zip": "404", "empty.zip": "no bacon-docker",
		"escape.zip": "", "absolute.zip": "", "link.tar.gz": "not a file", "broken.tar.gz": "",
	} {
		hash := sum(files[file])
		if file == "good.zip" {
			hash = sum([]byte("something else"))
		}
		err := install(file, hash)
		if file == "escape.zip" || file == "absolute.zip" {
			// Names are made local; nothing may appear outside in any case.
			if _, serr := os.Stat(filepath.Join(root, "outside.txt")); serr == nil {
				t.Errorf("%s wrote outside", file)
			}
			if _, serr := os.Stat(filepath.Join(filepath.VolumeName(root)+string(filepath.Separator), "abs", "outside.txt")); serr == nil {
				t.Errorf("%s wrote to the root", file)
			}
			i.Remove()
			continue
		}
		if err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v, want an error with %q", file, err, why)
		}
		if i.Installed() != "" {
			t.Errorf("%s was installed", file)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(root, "home", "docker-*")); len(left) != 0 {
		t.Error("left over:", left)
	}

	for _, file := range []string{"good.zip", "good.tar.gz"} {
		if err := install(file, sum(files[file])); err != nil {
			t.Fatal(file, err)
		}
		if i.Installed() != "docker-1-1" || read(prog) != "the program" || read("cli-plugins/docker-compose"+exe()) != "a plugin" || read("licenses/NOTICE.txt") != "notice" {
			t.Errorf("%s: installed %q, program %q", file, i.Installed(), read(prog))
		}
	}
	if read("licenses/more.txt") != "more" {
		t.Error("a name with ./ was not unpacked")
	}
	// Installers of bacon put it where all users run it from.
	if st, err := os.Stat(i.Dir); err != nil || runtime.GOOS != "windows" && st.Mode().Perm() != 0o755 {
		t.Errorf("the directory: %v, %v; want 0755", st.Mode(), err)
	}

	// A newer one takes the place of all that was there; a failed one of nothing.
	i.Release = "docker-2-1"
	if err := install("broken.tar.gz", sum(files["broken.tar.gz"])); err == nil || i.Installed() != "docker-1-1" {
		t.Error("a broken archive:", err, i.Installed())
	}
	if err := install("newer.zip", sum(files["newer.zip"])); err != nil {
		t.Fatal(err)
	}
	if i.Installed() != "docker-2-1" || read(prog) != "a newer program" || read("licenses/NOTICE.txt") != "" {
		t.Errorf("after the update: %q, %q", i.Installed(), read(prog))
	}
	if err := i.Remove(); err != nil || i.Installed() != "" {
		t.Error("removing:", err)
	}
}
