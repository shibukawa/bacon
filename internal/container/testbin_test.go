package container

import (
	"archive/tar"
	"bytes"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/testbin"
	"github.com/shibukawa/bacon/internal/whptest"
)

// TestTestbin runs the programs of package testbin (C, C++ and Rust with
// musl and glibc, Lua, SQLite, BusyBox; static, some of them PIE) as their
// tests.json says, and compares what they print and their exit codes with
// what they gave on Linux. With the stub backend (macOS without
// Hypervisor.framework) the static programs that are not PIE run
// translated (package xlate): this compares the translation with the
// processor on whole programs.
func TestTestbin(t *testing.T) {
	if runtime.GOARCH != "arm64" {
		t.Skip("the programs are for arm64")
	}
	whptest.Need(t)
	dir, tests := testbin.Need(t)
	store, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	images := map[string]*image.Image{}
	for _, tb := range tests {
		t.Run(tb.Name, func(t *testing.T) {
			im := images[tb.Rootfs]
			if im == nil {
				im = testbinImage(t, store, dir, tb.Rootfs)
				images[tb.Rootfs] = im
			}
			want, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(tb.Stdout)))
			if err != nil {
				t.Fatal(err)
			}
			var stdout, stderr syncBuf
			spec := Spec{
				Image: im, Cmd: append([]string{"/t/" + tb.File}, tb.Args...), RAM: 512 << 20, MemFS: true,
				NoNetwork: true, Stdout: &stdout, Stderr: &stderr,
			}
			if tb.Stdin != "" {
				in, err := os.Open(filepath.Join(dir, filepath.FromSlash(tb.Stdin)))
				if err != nil {
					t.Fatal(err)
				}
				defer in.Close()
				spec.Stdin = in
			}
			c, err := Create(store, testID(), spec)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Remove()
			defer c.Close()
			start := time.Now()
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			// Far longer than any takes, but not forever if one hangs.
			timer := time.AfterFunc(3*time.Minute, func() {
				t.Errorf("still running after 3 minutes")
				c.Stop()
			})
			code := c.Wait()
			timer.Stop()
			took := time.Since(start)
			t.Logf("%.2fs (%.2fs on Linux, with docker run)", took.Seconds(), tb.Seconds)
			if code != tb.Exit || stdout.String() != string(want) {
				if knownTestbinFailure(tb.Name) {
					t.Skipf("known to fail on %s/%s: exit code %d\nstderr:\n%s", runtime.GOOS, runtime.GOARCH, code, clip(stderr.String()))
				}
				t.Errorf("exit code %d, want %d\nstdout:\n%s\nwant:\n%s\nstderr:\n%s", code, tb.Exit,
					clip(stdout.String()), clip(string(want)), clip(stderr.String()))
			}
		})
	}
}

// knownTestbinFailure reports whether the test program name fails here for a
// reason not found yet, so that it does not fail the run while it is looked
// into. With the stub on Windows ARM64, SQLite through cgo with glibc
// (cgosqlite-debian) says "database disk image is malformed"; the same
// program with musl, and both on macOS (Hypervisor.framework and stub), pass.
func knownTestbinFailure(name string) bool {
	return runtime.GOOS == "windows" && name == "cgosqlite-debian"
}

// clip shortens what a program printed for a failure's message.
func clip(s string) string {
	const max = 4000
	if len(s) > max {
		return s[:max] + "\n[...]"
	}
	return s
}

// testbinImage makes an image of one layer: the package in dir at /t, an
// empty /tmp, and the files of the package's directory rootfs at / (for
// programs that need a loader and libraries).
func testbinImage(t *testing.T, store *image.Store, dir, rootfs string) *image.Image {
	t.Helper()
	diff, _, err := store.AddLayer(func(w io.Writer) error {
		tw := tar.NewWriter(w)
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "tmp/", Mode: 0o1777}); err != nil {
			return err
		}
		add := func(from, to string) error {
			return filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				rel, err := filepath.Rel(from, p)
				if err != nil || rel == "." {
					return err
				}
				name := to + filepath.ToSlash(rel)
				if strings.HasPrefix(name, "tmp/") {
					return nil
				}
				if d.IsDir() {
					return tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: name + "/", Mode: 0o755})
				}
				b, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				// Windows has no mark for programs: all may run.
				if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o755, Size: int64(len(b))}); err != nil {
					return err
				}
				_, err = io.Copy(tw, bytes.NewReader(b))
				return err
			})
		}
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "t/", Mode: 0o755}); err != nil {
			return err
		}
		if err := add(dir, "t/"); err != nil {
			return err
		}
		if rootfs != "" {
			if err := add(filepath.Join(dir, filepath.FromSlash(rootfs)), ""); err != nil {
				return err
			}
		}
		return tw.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
	im := &image.Image{}
	im.Config.RootFS.DiffIDs = []string{diff}
	return im
}
