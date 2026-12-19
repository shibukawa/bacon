package vfs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

func hostDir(t *testing.T, path string) *Inode {
	t.Helper()
	n, err := NewHostDir(path)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestHostMeta checks that what a container sets on files of a bind mount is
// there for the next one.
func TestHostMeta(t *testing.T) {
	base := t.TempDir()
	root := hostDir(t, base)
	if err := root.ChangeMeta(func() { root.Mode, root.UID = S_IFDIR|0o700, 70 }); err != nil {
		t.Skip("the file system cannot store it:", err)
	}
	dir, err := root.Create("dir", S_IFDIR|0o1750, 5, 6)
	if err != nil {
		t.Fatal(err)
	}
	f, err := dir.Create("file", S_IFREG|0o4711, 1000, 2000)
	if err != nil {
		t.Fatal(err)
	}
	other, err := dir.Create("other", S_IFREG|0o644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	other.ChangeMeta(func() { other.Mode, other.GID = S_IFREG|0o400, 9 })
	if _, err := dir.Symlink("link", "../some where/ünï", 0, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := dir.Symlink("link", "x", 0, 0); err != EEXIST {
		t.Errorf("a second link: %v", err)
	}
	if _, err := dir.Create("fifo", S_IFIFO|0o600, 0, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := dir.Create("sock", S_IFSOCK|0o600, 0, 0); err != nil {
		t.Fatal(err)
	}

	// Times: while the file is open for writing, and for later writes.
	old := time.Date(2001, 2, 3, 4, 5, 6, 700, time.UTC)
	if err := f.Data.(*HostData).Open(true); err != nil {
		t.Fatal(err)
	}
	f.Data.(*HostData).WriteAt([]byte("data"), 0)
	f.SetTimes(old, old)
	f.Data.(*HostData).Release()
	other.Data.(*HostData).WriteAt([]byte("data"), 0)
	other.SetTimes(old, old)
	other.Data.(*HostData).WriteAt([]byte("more"), 4)
	other.Data.(*HostData).Close()
	dir.SetTimes(old, old)

	root.FS.CloseFiles()
	again := hostDir(t, base)
	again.ShareHost()
	if again.Mode != S_IFDIR|0o700 || again.UID != 70 {
		t.Errorf("the root: mode %o, owner %d", again.Mode, again.UID)
	}
	d := again.Child("dir")
	if d.Mode != S_IFDIR|0o1750 || d.UID != 5 || d.GID != 6 {
		t.Errorf("the directory: mode %o, owner %d:%d", d.Mode, d.UID, d.GID)
	}
	if !d.Mtime.Truncate(time.Microsecond).Equal(old.Truncate(time.Microsecond)) {
		t.Errorf("the directory's time is %v", d.Mtime)
	}
	g := d.Child("file")
	if g.Mode != S_IFREG|0o4711 || g.UID != 1000 || g.GID != 2000 || content(g) != "data" {
		t.Errorf("the file: mode %o, owner %d:%d, %q", g.Mode, g.UID, g.GID, content(g))
	}
	if !g.Mtime.Truncate(time.Microsecond).Equal(old.Truncate(time.Microsecond)) {
		t.Errorf("the file's time is %v", g.Mtime)
	}
	o := d.Child("other")
	if o.Mode != S_IFREG|0o400 || o.GID != 9 || time.Since(o.Mtime) > time.Minute {
		t.Errorf("the other file: mode %o, group %d, time %v", o.Mode, o.GID, o.Mtime)
	}
	l := d.Child("link")
	if l == nil || !l.IsSymlink() || l.Link() != "../some where/ünï" {
		t.Errorf("the link: %+v", l)
	}
	if p := d.Child("fifo"); runtime.GOOS != "darwin" && (p == nil || p.Mode&S_IFMT != S_IFIFO) {
		t.Errorf("the FIFO: %+v", p)
	}
	if d.Child("sock") != nil {
		t.Error("the socket is on the host")
	}

	// Renaming and removing them.
	for _, name := range []string{"link", "sock", "file"} {
		if err := Rename(dir, name, dir, name+"2"); err != nil {
			t.Errorf("rename %s: %v", name, err)
		}
		if err := dir.Unlink(name + "2"); err != nil {
			t.Errorf("unlink %s: %v", name, err)
		}
	}
	// It is too late for a file without a name.
	if err := f.ChangeMeta(func() { f.Mode = S_IFREG | 0o600 }); err != nil {
		t.Error(err)
	}
	if err := Exchange(dir, "other", root, "dir"); err == nil {
		t.Error("a directory went into itself")
	}
	if _, err := root.Create("top", S_IFREG|0o640, 3, 3); err != nil {
		t.Fatal(err)
	}
	if err := Exchange(dir, "other", root, "top"); err != nil {
		t.Fatal(err)
	}
	last := hostDir(t, base)
	if a, b := last.Child("dir").Child("other"), last.Child("top"); a.Mode != S_IFREG|0o640 || b.Mode != S_IFREG|0o400 || content(b) != "datamore" {
		t.Errorf("after the exchange: %o and %o with %q", a.Mode, b.Mode, content(b))
	}
}

// TestHostTmpfile gives a file without a name (O_TMPFILE) one on the host.
func TestHostTmpfile(t *testing.T) {
	base := t.TempDir()
	root := hostDir(t, base)
	n := NewInode(root.FS, S_IFREG|0o600)
	n.Nlink, n.Data = 0, newMemData([]byte("contents"))
	if err := root.LinkHost("f", n); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(base, "f")); string(b) != "contents" || n.Nlink != 1 {
		t.Errorf("%q, %v, %d links", b, err, n.Nlink)
	}
}

// TestHostNames creates files with names that mean something to the host.
func TestHostNames(t *testing.T) {
	base := t.TempDir()
	in := filepath.Join(base, "in")
	os.Mkdir(in, 0o755)
	os.WriteFile(filepath.Join(base, "secret"), []byte("outside"), 0o644)
	names := []string{`..\out`, `sub\file`, "file:stream", "C:", "con", "NUL.txt", "lpt1", "dot.", "space ", "...", " .", "q?*<>|\"", "tab\t", "plain", "Ünï", "com", "con2"}
	root := hostDir(t, in)
	for i, name := range names {
		n, err := root.Create(name, S_IFREG|0o644, 0, uint32(i))
		if err != nil {
			t.Errorf("%q: %v", name, err)
			continue
		}
		n.Data.(*HostData).WriteAt([]byte(name), 0)
	}
	if ents, _ := os.ReadDir(base); len(ents) != 2 {
		t.Errorf("files outside of the mount: %v", ents)
	}
	root.FS.CloseFiles()
	again := hostDir(t, in)
	got, want := again.Names(), slices.Sorted(slices.Values(names))
	if !slices.Equal(got, want) {
		t.Errorf("names %q, want %q", got, want)
	}
	for _, name := range names {
		if c := again.Child(name); c != nil && content(c) != name {
			t.Errorf("%q contains %q", name, content(c))
		}
	}
	if err := root.LinkHost(`..\link`, root.Child("plain")); err != nil {
		t.Error(err)
	}
	if err := Rename(root, "plain", root, `..\moved`); err != nil {
		t.Error(err)
	}
	if err := Rename(root, `..\moved`, root, `..\secret`); err != nil {
		t.Error(err)
	}
	if err := root.Unlink(`..\secret`); err != nil {
		t.Error(err)
	}
	if _, err := root.Create(`..\dir`, S_IFDIR|0o755, 0, 0); err != nil {
		t.Error(err)
	}
	if ents, _ := os.ReadDir(base); len(ents) != 2 {
		t.Errorf("files outside of the mount: %v", ents)
	}
	if b, _ := os.ReadFile(filepath.Join(base, "secret")); string(b) != "outside" {
		t.Errorf("the file outside is %q", b)
	}
}

// TestHostLinkEscape puts a link to the outside where a container knows a
// directory: what it does there must not reach the outside.
func TestHostLinkEscape(t *testing.T) {
	base := t.TempDir()
	in, out := filepath.Join(base, "in"), filepath.Join(base, "out")
	os.MkdirAll(filepath.Join(in, "d"), 0o755)
	os.Mkdir(out, 0o755)
	os.WriteFile(filepath.Join(out, "f"), []byte("secret"), 0o644)
	os.WriteFile(filepath.Join(in, "d", "f"), []byte("own"), 0o644)
	a, b := hostDir(t, in), hostDir(t, in)
	d := a.Child("d")
	f := d.Child("f")
	// Another container with the same mount.
	if err := Rename(b, "d", b, "e"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Symlink("d", "../out", 0, 0); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 10)
	if n, err := f.Data.ReadAt(buf, 0); n > 0 {
		t.Errorf("read %q, %v", buf[:n], err)
	}
	if _, err := d.Create("new", S_IFREG|0o644, 0, 0); err == nil {
		t.Error("created a file")
	}
	if err := d.Unlink("f"); err == nil {
		t.Error("removed a file")
	}
	if _, err := os.Stat(filepath.Join(out, "new")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a new file outside: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(out, "f")); string(b) != "secret" {
		t.Errorf("the file outside is %q", b)
	}
}
