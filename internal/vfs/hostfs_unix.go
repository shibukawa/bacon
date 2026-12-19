//go:build !windows

package vfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"golang.org/x/sys/unix"
)

// hostRoot is the directory of the host that is mounted. Everything below it
// is reached from its descriptor, without leaving it through a link that a
// container made. A nil hostRoot uses paths as they are.
type hostRoot struct {
	dir  string
	root *os.Root // closed by the garbage collector
}

func openHostRoot(dir string) *hostRoot {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil
	}
	return &hostRoot{dir: dir, root: r}
}

// path is the root's, to open it again in a copy of the container.
func (r *hostRoot) path() string {
	if r == nil {
		return ""
	}
	return r.dir
}

// rel returns path relative to the root.
func (r *hostRoot) rel(path string) (string, bool) {
	if r == nil {
		return "", false
	}
	if path == r.dir {
		return ".", true
	}
	return strings.CutPrefix(path, strings.TrimSuffix(r.dir, "/")+"/")
}

func (r *hostRoot) open(path string, flag int) (*os.File, error) {
	if p, ok := r.rel(path); ok {
		return r.root.OpenFile(p, flag, 0o644)
	}
	return openHost(path, flag)
}

func (r *hostRoot) lstat(path string) (os.FileInfo, error) {
	if p, ok := r.rel(path); ok {
		return r.root.Lstat(p)
	}
	return os.Lstat(path)
}

func (r *hostRoot) mkdir(path string) error {
	if p, ok := r.rel(path); ok {
		return r.root.Mkdir(p, 0o755)
	}
	return os.Mkdir(path, 0o755)
}

func (r *hostRoot) remove(path string) error {
	if p, ok := r.rel(path); ok {
		return r.root.Remove(p)
	}
	return os.Remove(path)
}

func (r *hostRoot) rename(from, to string) error {
	a, ok := r.rel(from)
	b, ok2 := r.rel(to)
	if ok && ok2 {
		return r.root.Rename(a, b)
	}
	return os.Rename(from, to)
}

func (r *hostRoot) link(from, to string) error {
	a, ok := r.rel(from)
	b, ok2 := r.rel(to)
	if ok && ok2 {
		return r.root.Link(a, b)
	}
	return os.Link(from, to)
}

func (r *hostRoot) symlink(target, path string) error {
	if p, ok := r.rel(path); ok {
		return r.root.Symlink(target, p)
	}
	return errors.ErrUnsupported
}

func (r *hostRoot) mkfifo(path string) error {
	p, ok := r.rel(path)
	if !ok {
		return errors.ErrUnsupported
	}
	d, err := r.root.Open(filepath.Dir(p))
	if err != nil {
		return err
	}
	defer d.Close()
	return mkfifoAt(int(d.Fd()), filepath.Base(p))
}

func (r *hostRoot) stat(path string) (*hostEntry, error) {
	fi, err := r.lstat(path)
	if err != nil {
		return nil, err
	}
	return r.entry(path, fi), nil
}

func (r *hostRoot) entry(path string, fi os.FileInfo) *hostEntry {
	e := &hostEntry{path: path, name: filepath.Base(path), kind: S_IFREG, state: stateOf(fi), fi: fi}
	switch m := fi.Mode(); {
	case m&os.ModeSymlink != 0:
		e.kind = S_IFLNK
		if p, ok := r.rel(path); ok {
			e.target, _ = r.root.Readlink(p)
		} else {
			e.target, _ = os.Readlink(path)
		}
		return e
	case m.IsDir():
		e.kind = S_IFDIR
	case m&os.ModeNamedPipe != 0:
		e.kind = S_IFIFO
		return e
	}
	e.meta = readMeta(path)
	return e
}

// readDir lists a directory.
func (r *hostRoot) readDir(path string) ([]hostEntry, error) {
	d, err := r.open(path, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	out := make([]hostEntry, 0, len(names))
	for _, name := range names {
		if e, err := r.stat(filepath.Join(path, name)); err == nil {
			out = append(out, *e)
		}
	}
	return out, err
}

// names lists the names in a directory.
func (r *hostRoot) names(path string) ([]string, error) {
	d, err := r.open(path, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.Readdirnames(-1)
}

const statXattr = "user.containers.override_stat" // uid:gid:mode

// readMeta only reads, so a path will do.
func readMeta(path string) (m hostMeta) {
	var b [64]byte
	n, err := unix.Lgetxattr(path, statXattr, b[:])
	if err != nil {
		return m
	}
	if k, _ := fmt.Sscanf(string(b[:n]), "%d:%d:%o", &m.uid, &m.gid, &m.mode); k == 3 {
		m.hasMode, m.hasUID, m.hasGID = true, true, true
	}
	return m
}

// setMeta stores m at path, which may be open as f.
func (r *hostRoot) setMeta(path string, f *os.File, m hostMeta) error {
	kind := m.mode & S_IFMT
	if kind != S_IFREG && kind != S_IFDIR {
		return nil // other files cannot have the attribute
	}
	// The user needs access to their files, whatever the container says.
	perm := os.FileMode(m.mode & 0o777)
	if kind == S_IFDIR {
		perm |= 0o700
	} else {
		perm |= 0o600
	}
	if f == nil {
		var err error
		if f, err = r.open(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW); err != nil {
			return err
		}
		defer f.Close()
	}
	f.Chmod(perm)
	return unix.Fsetxattr(int(f.Fd()), statXattr, fmt.Appendf(nil, "%d:%d:0%o", m.uid, m.gid, m.mode), 0)
}

func (r *hostRoot) setTimes(path string, kind uint32, atime, mtime time.Time) error {
	if kind == S_IFREG || kind == S_IFDIR {
		if p, ok := r.rel(path); ok {
			return r.root.Chtimes(p, atime, mtime)
		}
		return os.Chtimes(path, atime, mtime)
	}
	if kind != S_IFLNK && kind != S_IFIFO {
		return nil
	}
	// A link's own times (lutimes), and a FIFO's without opening it.
	ts := []unix.Timespec{unix.NsecToTimespec(atime.UnixNano()), unix.NsecToTimespec(mtime.UnixNano())}
	p, ok := r.rel(path)
	if !ok {
		return unix.UtimesNanoAt(unix.AT_FDCWD, path, ts, unix.AT_SYMLINK_NOFOLLOW)
	}
	d, err := r.root.Open(filepath.Dir(p))
	if err != nil {
		return err
	}
	defer d.Close()
	return unix.UtimesNanoAt(int(d.Fd()), filepath.Base(p), ts, unix.AT_SYMLINK_NOFOLLOW)
}

// fixFileTimes is only needed on Windows.
func fixFileTimes(*os.File, time.Time, time.Time) bool { return false }

func resumeFileTimes(*os.File) {}

// Names are the same on both sides.
func hostName(name string) string  { return name }
func guestName(name string) string { return name }
