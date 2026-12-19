package vfs

import (
	"path"
	"sort"

	. "github.com/shibukawa/bacon/internal/linux"
)

// SnapshotOf is TakeSnapshot for a tree that has changed already: base is
// another tree made from the same layers, which shows how root once was.
// Files are the same if their contents come from the same place in a layer.
func SnapshotOf(base, root *Inode) *Snapshot {
	s := &Snapshot{meta: map[*Inode]inodeMeta{}, children: map[*Inode]map[string]*Inode{}, root: root}
	var walk func(was, now *Inode)
	walk = func(was, now *Inode) {
		m, cur := metaOf(was), metaOf(now)
		if a, ok := m.data.(*BlobData); ok {
			if b, ok := cur.data.(*BlobData); ok && a.sameAs(b) {
				m.data = cur.data
			}
		}
		if now.IsDir() {
			m.mtime = cur.mtime // unpacking the layers changed it as well
		}
		s.meta[now] = m
		if !now.IsDir() {
			return
		}
		kids, old := now.Entries(), was.Entries()
		s.children[now] = old
		for name, c := range old {
			if k := kids[name]; k != nil && k.Mode&S_IFMT == c.Mode&S_IFMT {
				old[name] = k // not replaced, but perhaps changed
				walk(c, k)
			}
		}
	}
	walk(base, root)
	return s
}

// sameAs reports whether both are the same part of the same layer.
func (b *BlobData) sameAs(o *BlobData) bool {
	return b.Off == o.Off && b.N == o.N && b.Layer == o.Layer && (b.Layer != 0 || b.R == o.R)
}

// Kinds of Change, as in the Docker API.
const (
	ChangeModify = 0
	ChangeAdd    = 1
	ChangeDelete = 2
)

// Change is a difference of a tree to a snapshot.
type Change struct {
	Path string
	Kind int
}

// Changes lists what changed since the snapshot, like docker diff: also the
// directories with changes in them. Paths for which skip returns true are
// left out, with all below them.
func (s *Snapshot) Changes(skip func(string) bool) []Change {
	out := []Change{}
	var added func(p string, n *Inode)
	added = func(p string, n *Inode) {
		out = append(out, Change{p, ChangeAdd})
		if n.IsDir() {
			for k, c := range n.Entries() {
				if cp := path.Join(p, k); !skip(cp) {
					added(cp, c)
				}
			}
		}
	}
	var dir func(p string, n *Inode) bool
	dir = func(p string, n *Inode) (changed bool) {
		now, old := n.Entries(), s.children[n]
		for k := range old {
			if cp := path.Join(p, k); now[k] == nil && !skip(cp) {
				out, changed = append(out, Change{cp, ChangeDelete}), true
			}
		}
		for k, c := range now {
			cp := path.Join(p, k)
			if skip(cp) {
				continue
			}
			o := old[k]
			if o == nil {
				added(cp, c)
				changed = true
				continue
			}
			mod := o != c || !s.same(c)
			if c.IsDir() && o == c && dir(cp, c) {
				mod = true
			}
			if c.IsDir() && o != c { // in the place of another
				for k, n := range c.Entries() {
					if np := path.Join(cp, k); !skip(np) {
						added(np, n)
					}
				}
			}
			if mod {
				out, changed = append(out, Change{cp, ChangeModify}), true
			}
		}
		return changed
	}
	dir("/", s.root)
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// same reports whether n is as in the snapshot. The time of a directory
// does not count: files that are left out may have changed it.
func (s *Snapshot) same(n *Inode) bool {
	was, now := s.meta[n], metaOf(n)
	if n.IsDir() {
		was.mtime = now.mtime
	}
	return was.equal(now)
}
