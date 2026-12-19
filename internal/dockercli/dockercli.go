// Package dockercli installs the docker CLI for bacon: Docker's CLI with
// compose and buildx, built by https://github.com/shibukawa/bacon-contrib.
// The package has the command as bacon-docker, which bacon runs for the
// commands of docker that it leaves to it; users run bacon (or docker, a name
// for bacon, see package alias).
package dockercli

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

// Release is the release of bacon-contrib that this bacon installs.
const Release = "docker-29.10.2-2"

// URL is where the packages of the release are.
const URL = "https://github.com/shibukawa/bacon-contrib/releases/download/" + Release + "/"

// A Package is the archive for one platform.
type Package struct {
	File   string
	SHA256 string // what the release says in SHA256SUMS; nothing else is installed
}

var packages = map[string]Package{
	"windows/arm64": {Release + "-windows-arm64.zip", "64551b1fbbcabfc565edad1d109a697a1cb0bd7fa22c867ec60f627827e4cd3d"},
	"windows/amd64": {Release + "-windows-x64.zip", "856ec45a8c0963d343347ddffb5a832302b788ca7d8e8946714ea33c35ad8247"},
	"linux/arm64":   {Release + "-linux-arm64.tar.gz", "e0fca66864f95146070fe21f35eff398a0e51350ef2e95adf3634e9fee3267bc"},
	"linux/amd64":   {Release + "-linux-x64.tar.gz", "6e06aca28d8e38ec3daec42d0f135e3b0f934373483ed2986897463978bc889c"},
	"darwin/arm64":  {Release + "-macos-arm64.tar.gz", "c0fc2aa1946ab7a598931d26169ff081e35b42ba1c429f9eeec025336005bd48"},
}

// ForThisMachine returns the package for the platform that bacon runs on.
func ForThisMachine() (Package, bool) { return For(runtime.GOOS, runtime.GOARCH) }

// For returns the package for a platform. The installers of bacon take it
// from here, so that they have what "bacon docker install" would install.
func For(goos, goarch string) (Package, bool) {
	p, ok := packages[goos+"/"+goarch]
	return p, ok
}

const (
	maxArchive  = 200 << 20 // the archives have about 35 MB
	maxUnpacked = 600 << 20
	stamp       = "RELEASE" // a file in the directory that names what is installed
)

// exe is the ending of programs.
func exe() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// An Installer keeps the package in a directory of its own.
type Installer struct {
	Dir string // gets bacon-docker, cli-plugins and licenses

	// For tests; the zero values are the release.
	URL     string
	Package *Package
	Release string
}

// Command is the path of bacon-docker.
func (i *Installer) Command() string { return filepath.Join(i.Dir, "bacon-docker"+exe()) }

func (i *Installer) release() string {
	if i.Release != "" {
		return i.Release
	}
	return Release
}

// Installed returns the release whose package is in the directory, or "".
func (i *Installer) Installed() string {
	b, err := os.ReadFile(filepath.Join(i.Dir, stamp))
	if err != nil {
		return ""
	}
	if _, err := os.Stat(i.Command()); err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Install downloads the package, checks it and puts it into the directory,
// in place of what was there. Nothing is changed if something is wrong.
func (i *Installer) Install(ctx context.Context) error {
	pkg, ok := ForThisMachine()
	if i.Package != nil {
		pkg, ok = *i.Package, true
	}
	if !ok {
		return fmt.Errorf("there is no docker command for %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	base := i.URL
	if base == "" {
		base = URL
	}
	fresh, err := fetch(ctx, base, pkg, filepath.Dir(i.Dir))
	if err != nil {
		return err
	}
	defer os.RemoveAll(fresh)
	if _, err := os.Stat(filepath.Join(fresh, "bacon-docker"+exe())); err != nil {
		return fmt.Errorf("%s has no bacon-docker", pkg.File)
	}
	if err := os.WriteFile(filepath.Join(fresh, stamp), []byte(i.release()+"\n"), 0o644); err != nil {
		return err
	}
	if err := os.RemoveAll(i.Dir); err != nil {
		return fmt.Errorf("the docker command that is there cannot be replaced (is it running?): %w", err)
	}
	return os.Rename(fresh, i.Dir)
}

// Fetch downloads the package from base, checks it and unpacks it as the
// directory dir, which must not exist. The installers of bacon take other
// packages of bacon-contrib with it.
func Fetch(ctx context.Context, base string, pkg Package, dir string) error {
	fresh, err := fetch(ctx, base, pkg, filepath.Dir(dir))
	if err != nil {
		return err
	}
	defer os.RemoveAll(fresh)
	return os.Rename(fresh, dir)
}

// fetch unpacks the package into a new directory in parent.
func fetch(ctx context.Context, base string, pkg Package, parent string) (string, error) {
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	archive, err := os.CreateTemp(parent, "docker-download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	if err := download(ctx, base+pkg.File, archive, pkg.SHA256); err != nil {
		return "", fmt.Errorf("%s: %w", pkg.File, err)
	}
	fresh, err := os.MkdirTemp(parent, "docker-unpack-*")
	if err != nil {
		return "", err
	}
	// It becomes the directory of the command, which installers of bacon
	// put where every user runs it from; MkdirTemp makes it 0700.
	err = os.Chmod(fresh, 0o755)
	if err == nil {
		if strings.HasSuffix(pkg.File, ".zip") {
			err = unzip(archive, fresh)
		} else {
			err = untar(archive, fresh)
		}
	}
	if err != nil {
		os.RemoveAll(fresh)
		return "", fmt.Errorf("%s: %w", pkg.File, err)
	}
	return fresh, nil
}

// Remove deletes the directory with the package.
func (i *Installer) Remove() error { return os.RemoveAll(i.Dir) }

// download writes the file at url to w and fails unless it has the hash.
func download(ctx context.Context, url string, w io.Writer, want string) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("the download answered %s", res.Status)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(res.Body, maxArchive+1))
	if err != nil {
		return err
	}
	if n > maxArchive {
		return errors.New("the download is larger than any package")
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("the download is not the file of the release: its SHA-256 is %s, not %s", got, want)
	}
	return nil
}

// target returns where the entry name of an archive goes below dir, and
// fails for names that would leave it.
func target(dir, name string) (string, error) {
	name = strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(name, `\`, "/")), "/")
	if name == "" {
		return dir, nil
	}
	if !filepath.IsLocal(filepath.FromSlash(name)) {
		return "", fmt.Errorf("the archive has a file outside of it: %s", name)
	}
	return filepath.Join(dir, filepath.FromSlash(name)), nil
}

// write makes the file p with what r has, at most left bytes.
func write(p string, r io.Reader, mode os.FileMode, left *int64) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(r, *left+1))
	*left -= n
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && *left < 0 {
		err = errors.New("the archive unpacks to more than any package")
	}
	return err
}

func unzip(f *os.File, dir string) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	z, err := zip.NewReader(f, st.Size())
	if err != nil {
		return err
	}
	left := int64(maxUnpacked)
	for _, e := range z.File {
		p, err := target(dir, e.Name)
		if err != nil {
			return err
		}
		if e.FileInfo().IsDir() {
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
			continue
		}
		if !e.Mode().IsRegular() {
			return fmt.Errorf("the archive has something that is not a file: %s", e.Name)
		}
		r, err := e.Open()
		if err != nil {
			return err
		}
		err = write(p, r, 0o755, &left)
		r.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func untar(f *os.File, dir string) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	t := tar.NewReader(gz)
	left := int64(maxUnpacked)
	for {
		h, err := t.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		p, err := target(dir, h.Name)
		if err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := write(p, t, os.FileMode(h.Mode)&0o755|0o644, &left); err != nil {
				return err
			}
		default: // no links: they could point anywhere
			return fmt.Errorf("the archive has something that is not a file: %s", h.Name)
		}
	}
}
