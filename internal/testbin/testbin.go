// Package testbin gives tests the Linux test programs that
// https://github.com/shibukawa/bacon-contrib builds (its directory testbin):
// programs in C, C++, Rust and Go, and Lua, SQLite and BusyBox, for Linux
// arm64, static or linked dynamically (with their loaders and libraries in
// a rootfs of the package), with what each printed when it ran on Linux.
// Tests run them in bacon and compare; on macOS without
// Hypervisor.framework that compares the translation of programs at low
// addresses (package xlate) with the processor.
//
// The archive of a pinned release is downloaded once into the user's cache
// directory and checked against its SHA-256 before it is unpacked.
package testbin

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/whptest"
)

// Release is the release of bacon-contrib whose programs the tests run.
const Release = "testbin-2"

// File is its archive, for Linux arm64.
const File = Release + "-linux-arm64.tar.gz"

// URL is where the archive is.
const URL = "https://github.com/shibukawa/bacon-contrib/releases/download/" + Release + "/" + File

// SHA256 is what the release says for File in SHA256SUMS; nothing else is
// unpacked.
const SHA256 = "60b99942d8886cff9a0ffa6172e6478f5e0265e391fe08e79245702d01c43636"

const (
	maxArchive  = 100 << 20 // testbin-2 has 24 MB
	maxUnpacked = 400 << 20
	done        = ".complete" // in the directory once all is unpacked
)

// A Test is one entry of tests.json: run /t/File with Args (argv[0] is
// /t/File) in a container that has the package at /t, an empty /tmp and
// the files of Rootfs, if any. It passes if the program prints what the
// file Stdout has and exits with Exit. Paths are relative to the package.
type Test struct {
	Name   string
	File   string
	Args   []string
	Stdin  string // a file that is the standard input; "" for none
	Rootfs string // a directory whose files are the container's; "" for none
	// Type is "static" (ET_EXEC without an interpreter), "static-pie" or
	// "dynamic".
	Type   string
	Stdout string
	Exit   int
	// Seconds is how long it took on Linux arm64 (GitHub's runner),
	// starting a container with Docker included.
	Seconds float64
}

var (
	once    sync.Once
	dir     string
	errOnce error
)

// Fetch returns the directory with the unpacked package, downloading it the
// first time. $BACON_TESTBIN_DIR names a directory to use instead (an
// unpacked package, from a build of bacon-contrib for example).
func Fetch() (string, error) {
	once.Do(func() { dir, errOnce = fetch() })
	return dir, errOnce
}

func fetch() (string, error) {
	if d := os.Getenv("BACON_TESTBIN_DIR"); d != "" {
		if _, err := os.Stat(filepath.Join(d, "tests.json")); err != nil {
			return "", fmt.Errorf("BACON_TESTBIN_DIR: %w", err)
		}
		return d, nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	parent := filepath.Join(cache, "bacon", "testbin")
	to := filepath.Join(parent, Release)
	if _, err := os.Stat(filepath.Join(to, done)); err == nil {
		return to, nil
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	archive, err := os.CreateTemp(parent, "download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := download(ctx, URL, archive, SHA256); err != nil {
		return "", fmt.Errorf("%s: %w", File, err)
	}
	fresh, err := os.MkdirTemp(parent, "unpack-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(fresh)
	if err := untar(archive, fresh); err != nil {
		return "", fmt.Errorf("%s: %w", File, err)
	}
	if err := os.WriteFile(filepath.Join(fresh, done), []byte(Release+"\n"), 0o644); err != nil {
		return "", err
	}
	// Another test process may have been quicker; then its directory is
	// as good. An incomplete one (killed while unpacking) is replaced.
	if err := os.Rename(fresh, to); err != nil {
		if _, serr := os.Stat(filepath.Join(to, done)); serr == nil {
			return to, nil
		}
		if rerr := os.RemoveAll(to); rerr != nil {
			return "", err
		}
		if err := os.Rename(fresh, to); err != nil {
			return "", err
		}
	}
	return to, nil
}

// Tests reads tests.json of the package in dir.
func Tests(dir string) ([]Test, error) {
	b, err := os.ReadFile(filepath.Join(dir, "tests.json"))
	if err != nil {
		return nil, err
	}
	var raw []struct {
		Name, File, Type, Stdout string
		Args                     []string
		Stdin, Rootfs            *string
		Exit                     int
		Seconds                  float64
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("tests.json: %w", err)
	}
	tests := make([]Test, 0, len(raw))
	for _, r := range raw {
		t := Test{Name: r.Name, File: r.File, Args: r.Args, Type: r.Type, Stdout: r.Stdout, Exit: r.Exit, Seconds: r.Seconds}
		if r.Stdin != nil {
			t.Stdin = *r.Stdin
		}
		if r.Rootfs != nil {
			t.Rootfs = *r.Rootfs
		}
		for _, p := range []string{t.File, t.Stdin, t.Rootfs, t.Stdout} {
			if p != "" && !filepath.IsLocal(filepath.FromSlash(p)) {
				return nil, fmt.Errorf("tests.json: %s: %q is not in the package", t.Name, p)
			}
		}
		if t.Name == "" || t.File == "" || t.Stdout == "" {
			return nil, fmt.Errorf("tests.json: an entry without a name, file or stdout")
		}
		tests = append(tests, t)
	}
	return tests, nil
}

// Need returns the package's directory and its tests, or skips the test if
// the package cannot be had (fails with BACON_TEST_REQUIRE=1, see
// whptest.Skip).
func Need(t testing.TB) (string, []Test) {
	t.Helper()
	d, err := Fetch()
	if err != nil {
		whptest.Skip(t, "no test programs:", err)
	}
	tests, err := Tests(d)
	if err != nil {
		t.Fatal(err)
	}
	return d, tests
}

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
		return errors.New("the download is larger than the package can be")
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("the download is not the file of the release: its SHA-256 is %s, not %s", got, want)
	}
	return nil
}

// target returns where the entry name of an archive goes below dir, and
// fails for names that would leave it.
func target(dir, name string) (string, error) {
	name = strings.TrimPrefix(path.Clean("/"+name), "/")
	if name == "" {
		return dir, nil
	}
	if !filepath.IsLocal(filepath.FromSlash(name)) {
		return "", fmt.Errorf("the archive has a file outside of it: %s", name)
	}
	return filepath.Join(dir, filepath.FromSlash(name)), nil
}

func untar(f *os.File, dir string) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	left := int64(maxUnpacked)
	for {
		h, err := tr.Next()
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
			if err := write(p, tr, os.FileMode(h.Mode)&0o755|0o644, &left); err != nil {
				return err
			}
		default: // no links: they could point anywhere
			return fmt.Errorf("the archive has something that is not a file: %s", h.Name)
		}
	}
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
		err = errors.New("the archive unpacks to more than the package can")
	}
	return err
}
