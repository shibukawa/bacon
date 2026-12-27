package androidimg

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/shibukawa/bacon/internal/androidfs"
)

// entry is a file of the root file system being assembled. Its contents are
// read from the image it came from when the tar is written, unless it was
// changed (data).
type entry struct {
	mode     fs.FileMode
	uid, gid uint32
	mtime    time.Time
	link     string
	rdev     uint64
	xattrs   map[string][]byte
	size     int64
	open     func() (io.ReaderAt, error) // nil with data
	data     []byte
}

// tree is a root file system by path ("" is the root, "system/bin/sh" a file).
type tree struct {
	m map[string]*entry
}

func newTree() *tree { return &tree{m: map[string]*entry{}} }

func clean(p string) string {
	p = path.Clean("/" + p)
	return strings.TrimPrefix(p, "/")
}

// get is the entry at p, or nil.
func (t *tree) get(p string) *entry { return t.m[clean(p)] }

// fromNode is an entry of a node of an image's file system.
func fromNode(f androidfs.FS, n *androidfs.Node) *entry {
	e := &entry{mode: n.Mode, uid: n.UID, gid: n.GID, mtime: n.Mtime, link: n.Link, rdev: n.Rdev, xattrs: n.Xattrs}
	if n.Mode.IsRegular() {
		e.size = n.Size
		e.open = func() (io.ReaderAt, error) { return f.Open(n) }
	}
	return e
}

// addFS puts the file system f at dir: what is there already is replaced,
// the root of f too (its owner, mode and label become those of dir, as a
// tar of f unpacked there does).
func (t *tree) addFS(dir string, f androidfs.FS) error {
	dir = clean(dir)
	return androidfs.Walk(f, func(p string, n *androidfs.Node) error {
		t.m[clean(dir+"/"+p)] = fromNode(f, n)
		return nil
	})
}

// copyFrom puts the files at the paths of f (relative to its root) at the
// same paths below dir, with everything below a directory; with skipOld a
// path that dir has already is left as it is. A path that f has not is an
// error.
func (t *tree) copyFrom(dir string, f androidfs.FS, skipOld bool, paths ...string) error {
	dir = clean(dir)
	want := map[string]bool{}
	for _, p := range paths {
		want[clean(p)] = true
	}
	found := map[string]bool{}
	dirs := map[string]*entry{} // of f, for the parents of what is copied
	var copied []string
	err := androidfs.Walk(f, func(p string, n *androidfs.Node) error {
		if n.Mode.IsDir() {
			dirs[p] = fromNode(f, n)
		}
		in := false
		for q := p; ; q = path.Dir(q) {
			if want[q] {
				found[q], in = true, true
				break
			}
			if q == "." || q == "/" || q == "" {
				break
			}
		}
		if !in {
			return nil
		}
		dst := clean(dir + "/" + p)
		if skipOld && t.m[dst] != nil {
			return nil
		}
		t.m[dst] = fromNode(f, n)
		copied = append(copied, p)
		return nil
	})
	if err != nil {
		return err
	}
	// The directories they are in, as a tar of them makes them: those of f.
	for _, p := range copied {
		for q := path.Dir(p); q != "." && q != ""; q = path.Dir(q) {
			dst := clean(dir + "/" + q)
			if t.m[dst] != nil {
				break
			}
			if e := dirs[q]; e != nil {
				t.m[dst] = e
			}
		}
	}
	for p := range want {
		if !found[p] {
			return fmt.Errorf("%s: not in the image", p)
		}
	}
	return nil
}

// remove takes away p and everything below it.
func (t *tree) remove(p string) {
	p = clean(p)
	delete(t.m, p)
	for k := range t.m {
		if strings.HasPrefix(k, p+"/") {
			delete(t.m, k)
		}
	}
}

// read is the contents of the regular file at p.
func (t *tree) read(p string) ([]byte, error) {
	e := t.get(p)
	if e == nil || !e.mode.IsRegular() {
		return nil, fmt.Errorf("%s: no such file", p)
	}
	if e.open == nil {
		return e.data, nil
	}
	r, err := e.open()
	if err != nil {
		return nil, err
	}
	b := make([]byte, e.size)
	if _, err := r.ReadAt(b, 0); err != nil && err != io.EOF {
		return nil, err
	}
	return b, nil
}

// write gives the file at p new contents; it keeps its owner, mode and
// label. A new file is root's, 0644, without a label.
func (t *tree) write(p string, b []byte) {
	p = clean(p)
	e := t.m[p]
	if e == nil {
		e = &entry{mode: 0o644, mtime: time.Unix(0, 0)}
		t.m[p] = e
	}
	e.open, e.data, e.size = nil, b, int64(len(b))
}

// edit changes the file at p by fn, if there is one.
func (t *tree) edit(p string, fn func(string) string) error {
	if t.get(p) == nil {
		return nil
	}
	b, err := t.read(p)
	if err != nil {
		return err
	}
	t.write(p, []byte(fn(string(b))))
	return nil
}

// first is the first of the files ps that there is, or nil.
func (t *tree) first(ps ...string) *entry {
	for _, p := range ps {
		if e := t.get(p); e != nil {
			return e
		}
	}
	return nil
}

// mkdir makes the directory p, root's, if there is nothing there.
func (t *tree) mkdir(p string) {
	if t.get(p) == nil {
		t.m[clean(p)] = &entry{mode: fs.ModeDir | 0o755, mtime: time.Unix(0, 0)}
	}
}

// symlink makes p a symbolic link to target, root's.
func (t *tree) symlink(p, target string) {
	t.m[clean(p)] = &entry{mode: fs.ModeSymlink | 0o777, link: target, mtime: time.Unix(0, 0)}
}

// exists tells whether p is there, following symbolic links that stay in
// the tree (relative ones, and absolute ones from the root).
func (t *tree) exists(p string) bool {
	return t.resolve(clean(p), 0) != nil
}

func (t *tree) resolve(p string, depth int) *entry {
	if depth > 40 {
		return nil
	}
	parts := strings.Split(p, "/")
	cur := ""
	for i, part := range parts {
		next := part
		if cur != "" {
			next = cur + "/" + part
		}
		e := t.m[next]
		if e == nil {
			return nil
		}
		if e.mode&fs.ModeSymlink != 0 {
			target := e.link
			if !strings.HasPrefix(target, "/") {
				target = path.Join(cur, target)
			}
			rest := strings.Join(parts[i+1:], "/")
			return t.resolve(clean(target+"/"+rest), depth+1)
		}
		cur = next
	}
	if cur == "" {
		return t.m[""]
	}
	return t.m[cur]
}

// writeTar writes the tree as a tar, sorted by path (a directory before
// what is in it), with the SELinux labels and other xattrs as PAX records.
func (t *tree) writeTar(w io.Writer, progress func(done, total int64)) error {
	paths := make([]string, 0, len(t.m))
	var total int64
	for p, e := range t.m {
		paths = append(paths, p)
		total += e.size
	}
	sort.Strings(paths)
	tw := tar.NewWriter(w)
	var done int64
	for _, p := range paths {
		e := t.m[p]
		name := "./" + p
		h := &tar.Header{
			Name: name, Uid: int(e.uid), Gid: int(e.gid), ModTime: e.mtime, Format: tar.FormatPAX,
			Mode: int64(e.mode.Perm()),
		}
		if e.mode&fs.ModeSetuid != 0 {
			h.Mode |= 0o4000
		}
		if e.mode&fs.ModeSetgid != 0 {
			h.Mode |= 0o2000
		}
		if e.mode&fs.ModeSticky != 0 {
			h.Mode |= 0o1000
		}
		switch {
		case e.mode.IsDir():
			h.Typeflag = tar.TypeDir
			if p != "" {
				h.Name += "/"
			}
		case e.mode&fs.ModeSymlink != 0:
			h.Typeflag, h.Linkname = tar.TypeSymlink, e.link
		case e.mode&fs.ModeDevice != 0:
			h.Typeflag = tar.TypeBlock
			if e.mode&fs.ModeCharDevice != 0 {
				h.Typeflag = tar.TypeChar
			}
			h.Devmajor, h.Devminor = int64(e.rdev>>8&0xfff), int64(e.rdev&0xff|e.rdev>>12&0xfff00)
		case e.mode&fs.ModeNamedPipe != 0:
			h.Typeflag = tar.TypeFifo
		case e.mode&fs.ModeSocket != 0:
			continue // tar has none: made at run time
		default:
			h.Typeflag, h.Size = tar.TypeReg, e.size
		}
		if len(e.xattrs) > 0 {
			h.PAXRecords = map[string]string{}
			for k, v := range e.xattrs {
				if k == "system.data" { // ext4's inline data, not an xattr to keep
					continue
				}
				h.PAXRecords["SCHILY.xattr."+k] = string(v)
			}
		}
		if err := tw.WriteHeader(h); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		if h.Typeflag != tar.TypeReg || e.size == 0 {
			continue
		}
		var r io.Reader = bytes.NewReader(e.data)
		if e.open != nil {
			ra, err := e.open()
			if err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
			r = io.NewSectionReader(ra, 0, e.size)
		}
		if n, err := io.Copy(tw, r); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		} else if n != e.size {
			return fmt.Errorf("%s: %d bytes of %d", p, n, e.size)
		}
		done += e.size
		if progress != nil {
			progress(done, total)
		}
	}
	return tw.Close()
}
