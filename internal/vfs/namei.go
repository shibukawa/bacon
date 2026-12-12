package vfs

import (
	"strings"

	. "github.com/shibukawa/tct/internal/linux"
)

const maxSymlinks = 40

// Mount attaches root at mountpoint.
func Mount(mountpoint, root *Inode) {
	mountpoint.mu.Lock()
	mountpoint.Mounted = root
	mountpoint.mu.Unlock()
	root.Parent = mountpoint.Parent
}

func cross(n *Inode) *Inode {
	for n.Mounted != nil {
		n = n.Mounted
	}
	return n
}

// Walker resolves paths relative to a root (chroot) directory.
type Walker struct {
	Root *Inode
	Self int // pid of the caller, for /proc/self
}

// Readlink returns a symlink's target as seen by the walker's caller.
func (w Walker) Readlink(n *Inode) string {
	if n.SelfLink {
		return itoa(w.Self)
	}
	return n.Link()
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// Lookup resolves path from cwd. If follow is false, a trailing symlink is
// returned as is.
func (w Walker) Lookup(cwd *Inode, path string, follow bool) (*Inode, error) {
	n, _, _, err := w.walk(cwd, path, follow, 0)
	return n, err
}

// LookupEntry is Lookup that also returns the directory entry the result was
// found at. dir is nil if there is none, as for ".." and /proc/self/fd/N.
func (w Walker) LookupEntry(cwd *Inode, path string, follow bool) (n, dir *Inode, name string, err error) {
	return w.walk(cwd, path, follow, 0)
}

// LookupParent resolves all but the last component and returns the parent
// directory, the final name, and the existing child (nil if absent).
func (w Walker) LookupParent(cwd *Inode, path string) (dir *Inode, name string, child *Inode, err error) {
	if path == "" {
		return nil, "", nil, ENOENT
	}
	trimmed := strings.TrimRight(path, "/")
	if trimmed == "" {
		r := cross(w.Root)
		return r, ".", r, nil
	}
	i := strings.LastIndexByte(trimmed, '/')
	dirPath, name := "", trimmed
	if i >= 0 {
		dirPath, name = trimmed[:i+1], trimmed[i+1:]
	}
	if dirPath == "" {
		dir = cross(cwd)
	} else {
		dir, err = w.Lookup(cwd, dirPath, true)
		if err != nil {
			return nil, "", nil, err
		}
	}
	if !dir.IsDir() {
		return nil, "", nil, ENOTDIR
	}
	switch name {
	case ".":
		return dir, name, dir, nil
	case "..":
		p := w.parent(dir)
		return p, name, p, nil
	}
	if len(name) > 255 {
		return nil, "", nil, ENAMETOOLONG
	}
	if c := dir.Child(name); c != nil {
		return dir, name, cross(c), nil
	}
	return dir, name, nil, nil
}

func (w Walker) parent(n *Inode) *Inode {
	root := cross(w.Root)
	if n == root || n == w.Root {
		return root
	}
	if n.Parent == nil {
		return root
	}
	return cross(n.Parent)
}

func (w Walker) walk(cwd *Inode, path string, follow bool, depth int) (*Inode, *Inode, string, error) {
	if path == "" {
		return nil, nil, "", ENOENT
	}
	cur := cross(cwd)
	if path[0] == '/' {
		cur = cross(w.Root)
	}
	var dir *Inode // cur is the entry name in it
	var name string
	parts := strings.Split(path, "/")
	trailingSlash := strings.HasSuffix(path, "/")
	for i, p := range parts {
		if p == "" || p == "." {
			if p == "." && !cur.IsDir() {
				return nil, nil, "", ENOTDIR
			}
			continue
		}
		if !cur.IsDir() {
			return nil, nil, "", ENOTDIR
		}
		if p == ".." {
			cur, dir = w.parent(cur), nil
			continue
		}
		if len(p) > 255 {
			return nil, nil, "", ENAMETOOLONG
		}
		next := cur.Child(p)
		if next == nil {
			return nil, nil, "", ENOENT
		}
		next = cross(next)
		at, atName := cur, p
		last := true
		for _, q := range parts[i+1:] {
			if q != "" {
				last = false
				break
			}
		}
		if next.IsSymlink() && (!last || follow || trailingSlash) {
			if depth >= maxSymlinks {
				return nil, nil, "", ELOOP
			}
			if next.Magic != nil {
				if m := next.Magic(); m != nil {
					cur, dir = m, nil
					continue
				}
				return nil, nil, "", ENOENT
			}
			t, d, dn, err := w.walk(cur, w.Readlink(next), true, depth+1)
			if err != nil {
				return nil, nil, "", err
			}
			next, at, atName = t, d, dn
		}
		cur, dir, name = next, at, atName
	}
	if trailingSlash && !cur.IsDir() {
		return nil, nil, "", ENOTDIR
	}
	return cur, dir, name, nil
}

// Path returns the absolute path of a directory relative to the walker root.
func (w Walker) Path(n *Inode) string {
	root := cross(w.Root)
	var parts []string
	for i := 0; i < 256 && n != root && n != w.Root; i++ {
		p := n.Parent
		if p == nil {
			break
		}
		// Mounted roots: find the mountpoint in the parent.
		name := ""
		for k, c := range p.Entries() {
			if c == n || cross(c) == n {
				name = k
				break
			}
		}
		if name == "" {
			break
		}
		parts = append(parts, name)
		n = cross(p)
	}
	if len(parts) == 0 {
		return "/"
	}
	var b strings.Builder
	for i := len(parts) - 1; i >= 0; i-- {
		b.WriteByte('/')
		b.WriteString(parts[i])
	}
	return b.String()
}
