package vfs

import (
	"archive/tar"
	"bytes"
	"path"
	"sort"

	. "github.com/shibukawa/bacon/internal/linux"
)

// Comparing two trees by path: the files of a container against a fresh tree
// of its image (docker diff, docker commit). Unlike Snapshot this does not
// need a record taken before the changes, which a container that outlives
// the server would not have. File contents count as equal when both come
// from the same place of the same image layer.

// Kinds of Change, as in the Docker API.
const (
	ChangeModify = 0
	ChangeAdd    = 1
	ChangeDelete = 2
)

// Change is an entry of docker diff.
type Change struct {
	Path string
	Kind int
}

// sameData reports whether two files have the same contents without reading
// them: the same object, or the same part of one image layer.
func sameData(a, b Data) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if a == b {
		return true
	}
	x, ok1 := a.(*BlobData)
	y, ok2 := b.(*BlobData)
	if !ok1 || !ok2 || x.Off != y.Off || x.N != y.N {
		return false
	}
	return x.R == y.R || x.Layer != 0 && x.Layer == y.Layer
}

// sameMeta compares what a layer records of two inodes. Times of directories
// are left out: they change with every entry, which is reported by itself.
func sameMeta(a, b *Inode) bool {
	x, y := metaOf(a), metaOf(b)
	if x.mode != y.mode || x.uid != y.uid || x.gid != y.gid || x.rdev != y.rdev || x.target != y.target || len(x.xattr) != len(y.xattr) {
		return false
	}
	for k, v := range x.xattr {
		if w, ok := y.xattr[k]; !ok || !bytes.Equal(v, w) {
			return false
		}
	}
	if a.IsDir() {
		return true
	}
	return x.mtime.Equal(y.mtime) && sameData(x.data, y.data)
}

// compareTrees walks now against base. It calls changed for each path that
// differs, parents before children; a parent directory whose own metadata is
// unchanged comes only once something below it changed (as ChangeModify).
// Paths for which skip returns true, and sockets, are left out.
func compareTrees(base, now *Inode, skip func(string) bool, changed func(p string, kind int, n *Inode) error) error {
	if skip == nil {
		skip = func(string) bool { return false }
	}
	var pending []pendingDir
	report := func(p string, kind int, n *Inode) error {
		ps := pending
		pending = nil
		for _, d := range ps {
			if err := changed(d.path, ChangeModify, d.n); err != nil {
				return err
			}
		}
		return changed(p, kind, n)
	}
	var walk func(p string, b, n *Inode) error
	// all reports everything below a new directory.
	var all func(p string, n *Inode) error
	all = func(p string, n *Inode) error {
		now := n.Entries()
		for _, k := range sortedNames(now) {
			c, cp := now[k], path.Join(p, k)
			if skip(cp) || c.Mode&S_IFMT == S_IFSOCK {
				continue
			}
			if err := report(cp, ChangeAdd, c); err != nil {
				return err
			}
			if c.IsDir() {
				if err := all(cp, c); err != nil {
					return err
				}
			}
		}
		return nil
	}
	walk = func(p string, b, n *Inode) error {
		old, now := b.Entries(), n.Entries()
		var gone []string
		for k := range old {
			if now[k] == nil && !skip(path.Join(p, k)) {
				gone = append(gone, k)
			}
		}
		sort.Strings(gone)
		for _, k := range gone {
			if err := report(path.Join(p, k), ChangeDelete, old[k]); err != nil {
				return err
			}
		}
		for _, k := range sortedNames(now) {
			c, cp := now[k], path.Join(p, k)
			if skip(cp) || c.Mode&S_IFMT == S_IFSOCK {
				continue
			}
			o := old[k]
			if o == nil {
				if err := report(cp, ChangeAdd, c); err != nil {
					return err
				}
				if c.IsDir() {
					if err := all(cp, c); err != nil {
						return err
					}
				}
				continue
			}
			if o.Mode&S_IFMT != c.Mode&S_IFMT {
				// Another kind of file: the old one is replaced as a whole.
				if err := report(cp, ChangeModify, c); err != nil {
					return err
				}
				if c.IsDir() {
					if err := all(cp, c); err != nil {
						return err
					}
				}
				continue
			}
			depth := len(pending)
			if !sameMeta(o, c) {
				if err := report(cp, ChangeModify, c); err != nil {
					return err
				}
			} else if c.IsDir() {
				pending = append(pending, pendingDir{cp, c})
			}
			if c.IsDir() {
				if err := walk(cp, o, c); err != nil {
					return err
				}
				if len(pending) > depth {
					pending = pending[:depth]
				}
			}
		}
		return nil
	}
	return walk("/", base, now)
}

func sortedNames(m map[string]*Inode) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Changes lists how the tree now differs from base (docker diff), sorted by
// path.
func Changes(base, now *Inode, skip func(string) bool) ([]Change, error) {
	var out []Change
	err := compareTrees(base, now, skip, func(p string, kind int, _ *Inode) error {
		out = append(out, Change{p, kind})
		return nil
	})
	sort.SliceStable(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, err
}

// WriteChanges writes how the tree now differs from base as an OCI layer tar,
// with whiteouts for deleted files, and reports whether there were changes.
// The tar is not closed.
func WriteChanges(tw *tar.Writer, base, now *Inode, skip func(string) bool) (bool, error) {
	d := &differ{tw: tw, links: map[*Inode]string{}}
	err := compareTrees(base, now, skip, func(p string, kind int, n *Inode) error {
		d.changed = true
		if kind == ChangeDelete {
			return d.mark(path.Join(path.Dir(p), ".wh."+path.Base(p)))
		}
		return d.emit(p, n)
	})
	return d.changed, err
}
