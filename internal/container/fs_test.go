package container

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestHostMeta runs testdata/hostmeta in a bind mount: the mode and times it
// sets, its symbolic link and its FIFO are on the host afterwards.
func TestHostMeta(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("modes, links and FIFOs stay in the container on Windows")
	}
	dir := t.TempDir()
	runGuestGoWith(t, "hostmeta", func(s *Spec) {
		s.Binds = []Bind{{Host: dir, Guest: "/mnt"}}
		s.Cmd = append(s.Cmd, "/mnt")
	})
	fi, err := os.Stat(filepath.Join(dir, "f"))
	if err != nil || fi.Mode() != 0o640 || !fi.ModTime().Equal(time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)) {
		t.Errorf("f on the host: %v %v %v", fi.Mode(), fi.ModTime(), err)
	}
	if target, err := os.Readlink(filepath.Join(dir, "l")); err != nil || target != "../lib/node_modules/x/cli.js" {
		t.Errorf("l on the host: %q %v", target, err)
	}
	fi, err = os.Lstat(filepath.Join(dir, "l"))
	if err != nil || !fi.ModTime().Equal(time.Date(2002, 3, 4, 5, 6, 7, 0, time.UTC)) {
		t.Errorf("times of l on the host: %v %v", fi.ModTime(), err)
	}
	if fi, err := os.Lstat(filepath.Join(dir, "p")); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		t.Errorf("p on the host: %v %v", fi, err)
	}
}

// TestSplice runs testdata/splice: splice, tee and vmsplice.
func TestSplice(t *testing.T) { runGuestGo(t, "splice") }

// TestSpliceStdin runs testdata/splice with input from the host: splice
// reads it as from a pipe (pm install -S takes an APK so).
func TestSpliceStdin(t *testing.T) {
	want := strings.Repeat("an APK from the host. ", 3000)
	runGuest(t, guestImage(t, "splice"), []string{"/splice"}, func(s *Spec) {
		s.Stdin = strings.NewReader(want)
		s.Env = append(s.Env, "SPLICE_STDIN="+want)
	})
}

// TestFallocateFS runs testdata/fallocate on a file in memory, in the
// container's writable layer on disk and in a bind mount.
func TestFallocateFS(t *testing.T) {
	t.Run("memfs", func(t *testing.T) { runGuestGo(t, "fallocate") })
	t.Run("disk", func(t *testing.T) {
		runGuestGoWith(t, "fallocate", func(s *Spec) { s.MemFS = false })
	})
	t.Run("bind", func(t *testing.T) {
		dir := t.TempDir()
		runGuestGoWith(t, "fallocate", func(s *Spec) {
			s.Binds = []Bind{{Host: dir, Guest: "/mnt"}}
			s.Cmd = append(s.Cmd, "/mnt/falloc")
		})
	})
}
