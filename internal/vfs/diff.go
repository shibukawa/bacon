package vfs

import (
	"archive/tar"
	"bytes"
	"io"
	"path"
	"sort"
	"strings"
	"time"

	. "github.com/shibukawa/tct/internal/linux"
)

// Snapshot records the state of a tree so that later changes can be written
// as an image layer. File contents are compared by identity: layer data is
// immutable and the first write to a file replaces Inode.Data (copy-up).
// It must therefore be taken on a tree whose files still come from layers.
type Snapshot struct {
	meta     map[*Inode]inodeMeta
	children map[*Inode]map[string]*Inode
	root     *Inode
}

type inodeMeta struct {
	mode, uid, gid uint32
	rdev           uint64
	mtime          time.Time
	target         string
	data           Data
	xattr          map[string][]byte
}

func metaOf(n *Inode) inodeMeta {
	n.mu.Lock()
	defer n.mu.Unlock()
	m := inodeMeta{mode: n.Mode, uid: n.UID, gid: n.GID, rdev: n.Rdev, mtime: n.Mtime, target: n.Target, data: n.Data}
	if len(n.Xattr) > 0 {
		m.xattr = make(map[string][]byte, len(n.Xattr))
		for k, v := range n.Xattr {
			m.xattr[k] = v
		}
	}
	return m
}

func (a inodeMeta) equal(b inodeMeta) bool {
	if a.mode != b.mode || a.uid != b.uid || a.gid != b.gid || a.rdev != b.rdev ||
		!a.mtime.Equal(b.mtime) || a.target != b.target || a.data != b.data || len(a.xattr) != len(b.xattr) {
		return false
	}
	for k, v := range a.xattr {
		if w, ok := b.xattr[k]; !ok || !bytes.Equal(v, w) {
			return false
		}
	}
	return true
}

// TakeSnapshot records the tree below root. Mounted file systems are not
// entered: a mountpoint is recorded as the directory or file it covers.
func TakeSnapshot(root *Inode) *Snapshot {
	s := &Snapshot{meta: map[*Inode]inodeMeta{}, children: map[*Inode]map[string]*Inode{}, root: root}
	var walk func(n *Inode)
	walk = func(n *Inode) {
		if _, seen := s.meta[n]; seen {
			return
		}
		s.meta[n] = metaOf(n)
		if !n.IsDir() {
			return
		}
		kids := n.Entries()
		s.children[n] = kids
		for _, c := range kids {
			walk(c)
		}
	}
	walk(root)
	return s
}

// WriteDiff writes the changes made to the tree since the snapshot as an OCI
// layer tar (with whiteouts) and reports whether there were any. Paths for
// which skip returns true ("/etc/hosts") are left out. The tar is not closed.
func (s *Snapshot) WriteDiff(tw *tar.Writer, skip func(path string) bool) (bool, error) {
	d := &differ{s: s, tw: tw, skip: skip, links: map[*Inode]string{}}
	if d.skip == nil {
		d.skip = func(string) bool { return false }
	}
	// The root's mtime changes with every new top-level entry; only an
	// explicit chmod/chown of / is worth recording.
	was, now := s.meta[s.root], metaOf(s.root)
	if was.mode != now.mode || was.uid != now.uid || was.gid != now.gid {
		if err := d.emit("/", s.root); err != nil {
			return false, err
		}
	}
	if err := d.dir("/", s.root, s.children[s.root]); err != nil {
		return false, err
	}
	return d.changed, nil
}

// WriteTar writes the whole tree as a tar without whiteouts (docker export).
func WriteTar(tw *tar.Writer, root *Inode) error {
	d := &differ{s: &Snapshot{root: root}, tw: tw, skip: func(string) bool { return false }, links: map[*Inode]string{}}
	return d.dir("/", root, nil)
}

type differ struct {
	s       *Snapshot
	tw      *tar.Writer
	skip    func(string) bool
	links   map[*Inode]string // files already in this layer, for hard links
	pending []pendingDir      // unchanged parents, written once a child needs them
	changed bool
	mounts  bool                // enter mounted host directories
	name    func(string) string // of the tar entry for a path, or nil
}

type pendingDir struct {
	path string
	n    *Inode
}

// dir compares directory n with the children it had in the snapshot (nil if
// the directory itself is new).
func (d *differ) dir(p string, n *Inode, old map[string]*Inode) error {
	now := n.Entries()
	names := make([]string, 0, len(now)+len(old))
	for k := range now {
		names = append(names, k)
	}
	gone := []string{}
	for k := range old {
		if now[k] == nil {
			gone = append(gone, k)
		}
	}
	sort.Strings(names)
	sort.Strings(gone)
	for _, k := range gone {
		cp := path.Join(p, k)
		if d.skip(cp) {
			continue
		}
		if err := d.mark(path.Join(p, ".wh."+k)); err != nil {
			return err
		}
	}
	for _, k := range names {
		c, cp := now[k], path.Join(p, k)
		if m := cross(c); d.mounts && m.Host != "" {
			c = m
		}
		if d.skip(cp) || c.Mode&S_IFMT == S_IFSOCK {
			continue
		}
		o := old[k]
		if o != c {
			if err := d.emit(cp, c); err != nil {
				return err
			}
			if c.IsDir() {
				if o != nil && o.IsDir() {
					if err := d.mark(path.Join(cp, ".wh..wh..opq")); err != nil {
						return err
					}
				}
				if err := d.dir(cp, c, nil); err != nil {
					return err
				}
			}
			continue
		}
		depth := len(d.pending)
		if !d.s.meta[c].equal(metaOf(c)) {
			if err := d.emit(cp, c); err != nil {
				return err
			}
		} else if c.IsDir() {
			d.pending = append(d.pending, pendingDir{cp, c})
		}
		if c.IsDir() {
			if err := d.dir(cp, c, d.s.children[c]); err != nil {
				return err
			}
			if len(d.pending) > depth {
				d.pending = d.pending[:depth]
			}
		}
	}
	return nil
}

// flush writes the headers of unchanged parent directories, so the layer
// does not depend on how an unpacker creates missing parents.
func (d *differ) flush() error {
	ps := d.pending
	d.pending = nil
	for _, p := range ps {
		if err := d.tw.WriteHeader(header(p.path, p.n)); err != nil {
			return err
		}
	}
	return nil
}

// mark writes a whiteout or opaque marker.
func (d *differ) mark(p string) error {
	if err := d.flush(); err != nil {
		return err
	}
	d.changed = true
	return d.tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: strings.TrimPrefix(p, "/"), ModTime: time.Unix(0, 0)})
}

func (d *differ) emit(p string, n *Inode) error {
	if err := d.flush(); err != nil {
		return err
	}
	d.changed = true
	h := header(p, n)
	if d.name != nil {
		h.Name = d.name(p)
		if n.IsDir() && !strings.HasSuffix(h.Name, "/") {
			h.Name += "/"
		}
	}
	if !n.IsDir() {
		if first, ok := d.links[n]; ok {
			h.Typeflag, h.Linkname, h.Size = tar.TypeLink, first, 0
			return d.tw.WriteHeader(h)
		}
		d.links[n] = h.Name
	}
	if err := d.tw.WriteHeader(h); err != nil {
		return err
	}
	if h.Typeflag == tar.TypeReg && h.Size > 0 {
		k, err := io.Copy(d.tw, io.NewSectionReader(n.Data, 0, h.Size))
		if err != nil {
			return err
		}
		if k != h.Size {
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

// header describes n as a tar entry.
func header(p string, n *Inode) *tar.Header {
	m := metaOf(n)
	h := &tar.Header{
		Name: strings.TrimPrefix(p, "/"), Mode: int64(m.mode & 0o7777),
		Uid: int(m.uid), Gid: int(m.gid), ModTime: m.mtime, Format: tar.FormatPAX,
	}
	switch m.mode & S_IFMT {
	case S_IFDIR:
		h.Typeflag = tar.TypeDir
		h.Name += "/"
		if p == "/" {
			h.Name = "./"
		}
	case S_IFLNK:
		h.Typeflag, h.Linkname = tar.TypeSymlink, m.target
	case S_IFCHR, S_IFBLK:
		h.Typeflag = tar.TypeChar
		if m.mode&S_IFMT == S_IFBLK {
			h.Typeflag = tar.TypeBlock
		}
		h.Devmajor = int64(m.rdev>>8&0xfff | m.rdev>>32&^0xfff)
		h.Devminor = int64(m.rdev&0xff | m.rdev>>12&^0xff)
	case S_IFIFO:
		h.Typeflag = tar.TypeFifo
	default:
		h.Typeflag = tar.TypeReg
		if m.data != nil {
			h.Size = m.data.Size()
		}
	}
	if len(m.xattr) > 0 {
		h.PAXRecords = map[string]string{}
		for k, v := range m.xattr {
			h.PAXRecords["SCHILY.xattr."+k] = string(v)
		}
	}
	return h
}
