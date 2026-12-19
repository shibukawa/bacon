package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/shibukawa/bacon/internal/virgl"
)

// virglPkg puts virglrenderer of bacon-contrib for the system into a
// directory: lib/, libexec/ and licenses/ of the release's archive, after
// checking it against the SHA-256 in internal/virgl.
func virglPkg(args []string) error {
	fl := flag.NewFlagSet("virgl", flag.ExitOnError)
	goos := fl.String("goos", runtime.GOOS, "system of the installer")
	goarch := fl.String("goarch", runtime.GOARCH, "architecture of the installer")
	out := fl.String("out", "", "directory to fill")
	fl.Parse(args)
	if *out == "" {
		usage()
	}
	f, ok := virgl.ReleaseFiles[*goos+"/"+*goarch]
	if !ok {
		return fmt.Errorf("bacon-contrib has no virglrenderer for %s/%s", *goos, *goarch)
	}
	if !strings.HasSuffix(f.File, ".tar.gz") {
		return fmt.Errorf("%s: only .tar.gz archives are unpacked here", f.File)
	}
	url := virgl.ReleaseURL + f.File
	fmt.Printf("%s -> %s\n", url, *out)
	tmp, err := os.CreateTemp("", "virgl-*.tar.gz")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	resp, err := http.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != f.SHA256 {
		return fmt.Errorf("%s: SHA-256 %s, want %s", f.File, got, f.SHA256)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return untarInto(tmp, *out)
}

// untarInto unpacks a gzipped tar of regular files and directories into
// dir, refusing names that would leave it.
func untarInto(r io.Reader, dir string) error {
	zr, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	tr := tar.NewReader(zr)
	for {
		hd, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.FromSlash(strings.TrimPrefix(hd.Name, "./"))
		if name == "" || name == "." {
			continue
		}
		p := filepath.Join(root, name)
		if rel, err := filepath.Rel(root, p); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("%s: outside the directory", hd.Name)
		}
		switch hd.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			w, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, os.FileMode(hd.Mode)&0o755|0o644)
			if err != nil {
				return err
			}
			_, err = io.Copy(w, tr)
			if cerr := w.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("%s: not a file or directory", hd.Name)
		}
	}
}
