package vfs

import (
	"strconv"
	"strings"

	. "github.com/shibukawa/bacon/internal/linux"
)

const maxSymlinks = 40

// Mount attaches root at mountpoint.
func Mount(mountpoint, root *Inode) {
	mountpoint.mu.Lock()
	mountpoint.Mounted = root
	mountpoint.mu.Unlock()
	root.Parent = mountpoint.Parent
	treeGen.Add(1)
}

// Bind shows root, a file or directory of the tree, at mountpoint as well
// (mount --bind). Unlike Mount it leaves root where it is: its parent stays
// that of its own place, and ".." from it goes back the way a path came
// (Walker.walk). Paths of names below it (Walker.Path, getcwd) are those of
// its own place.
func Bind(mountpoint, root *Inode) {
	mountpoint.mu.Lock()
	mountpoint.Mounted = root
	mountpoint.mu.Unlock()
	treeGen.Add(1)
}

// Mountpoint returns the inode at which what entry shows is mounted: the
// last of entry and what is mounted on it whose Mounted is the top, or nil if
// nothing is mounted on entry.
func Mountpoint(entry *Inode) *Inode {
	var on *Inode
	for n := entry; n.Mounted != nil; n = n.Mounted {
		on = n
	}
	return on
}

// Unmount detaches what was mounted at mountpoint.
func Unmount(mountpoint *Inode) {
	mountpoint.mu.Lock()
	mountpoint.Mounted = nil
	mountpoint.mu.Unlock()
	treeGen.Add(1)
}

// Crossed is n, or what is mounted on it.
func Crossed(n *Inode) *Inode { return cross(n) }

// cross is what is mounted on n as w sees it.
func (w Walker) cross(n *Inode) *Inode {
	if w.Mounts == nil {
		return cross(n)
	}
	return w.Mounts.cross(n)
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
	// Mounts, if set, are those of the caller's own mount namespace: they
	// come before the ones of all.
	Mounts *Mounts
	Self   int // pid of the caller, for /proc/self
	// Thread is the caller's thread id, for /proc/thread-self.
	Thread int
	// Caller is asked for the permissions of a lookup; nil skips the checks.
	Caller Caller
}

// Caller is who looks up a path.
type Caller interface {
	// Search reports whether dir may be searched (its x bit). It is not
	// asked about directories that everyone may search.
	Search(dir *Inode) error
}

func (w Walker) search(dir *Inode) error {
	if w.Caller == nil || dir.Mode&0o111 == 0o111 {
		return nil
	}
	return w.Caller.Search(dir)
}

// FollowMagic returns what the magic link n stands for.
func (w Walker) FollowMagic(n *Inode) (*Inode, error) {
	if n.Guard != nil && w.Caller != nil {
		if err := n.Guard(w.Caller); err != nil {
			return nil, err
		}
	}
	if m := n.Magic(); m != nil {
		return m, nil
	}
	return nil, ENOENT
}

// Readlink returns a symlink's target as seen by the walker's caller.
func (w Walker) Readlink(n *Inode) string {
	if n.SelfLink {
		if n.Target != "" {
			return strconv.Itoa(w.Self) + "/" + n.Target + "/" + strconv.Itoa(w.Thread)
		}
		return strconv.Itoa(w.Self)
	}
	if r := n.remote(); r != nil {
		s, _ := r.Readlink(w.Caller, n)
		return s
	}
	return n.Link()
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
		r := w.cross(w.Root)
		return r, ".", r, nil
	}
	i := strings.LastIndexByte(trimmed, '/')
	dirPath, name := "", trimmed
	if i >= 0 {
		dirPath, name = trimmed[:i+1], trimmed[i+1:]
	}
	if dirPath == "" {
		dir = w.cross(cwd)
	} else {
		dir, err = w.Lookup(cwd, dirPath, true)
		if err != nil {
			return nil, "", nil, err
		}
	}
	if !dir.IsDir() {
		return nil, "", nil, ENOTDIR
	}
	if err := w.search(dir); err != nil {
		return nil, "", nil, err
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
	c, err := dir.Lookup(w.Caller, name)
	switch {
	case err == nil:
		return dir, name, w.cross(c), nil
	case err != ENOENT:
		return nil, "", nil, err
	}
	return dir, name, nil, nil
}

func (w Walker) parent(n *Inode) *Inode {
	root := w.cross(w.Root)
	if n == root || n == w.Root {
		return root
	}
	if n.Parent == nil {
		return root
	}
	return w.cross(n.Parent)
}

// Canonical resolves path as Lookup does (following links) and names what
// it finds by the way to it: as Linux names a file by the mounts it is
// reached through, where Path, going up from the file, names a directory
// bound in several places by its first. cwdPath is the name of cwd.
func (w Walker) Canonical(cwd *Inode, cwdPath, path string) (string, *Inode, error) {
	return w.canonical(cwd, cwdPath, path, 0)
}

func (w Walker) canonical(cwd *Inode, cwdPath, p string, depth int) (string, *Inode, error) {
	if p == "" {
		return "", nil, ENOENT
	}
	cur, at := w.cross(cwd), cwdPath
	if p[0] == '/' {
		cur, at = w.cross(w.Root), "/"
	}
	for _, c := range strings.Split(p, "/") {
		switch c {
		case "", ".":
			continue
		case "..":
			cur = w.parent(cur)
			if i := strings.LastIndexByte(at, '/'); i > 0 {
				at = at[:i]
			} else {
				at = "/"
			}
			continue
		}
		if !cur.IsDir() {
			return "", nil, ENOTDIR
		}
		next, err := cur.Lookup(w.Caller, c)
		if err != nil {
			return "", nil, err
		}
		next = w.cross(next)
		if next.IsSymlink() && next.Magic == nil {
			if depth >= maxSymlinks {
				return "", nil, ELOOP
			}
			np, n, err := w.canonical(cur, at, w.Readlink(next), depth+1)
			if err != nil {
				return "", nil, err
			}
			cur, at = n, np
			continue
		}
		cur = next
		if at == "/" {
			at = "/" + c
		} else {
			at += "/" + c
		}
	}
	return at, cur, nil
}

func (w Walker) walk(cwd *Inode, path string, follow bool, depth int) (*Inode, *Inode, string, error) {
	if path == "" {
		return nil, nil, "", ENOENT
	}
	cur := w.cross(cwd)
	if path[0] == '/' {
		cur = w.cross(w.Root)
	}
	var dir *Inode // cur is the entry name in it
	var name string
	// up is where ".." goes from the roots of bind mounts that the walk went
	// into: their own parents are elsewhere.
	var up map[*Inode]*Inode
	parts := strings.Split(path, "/")
	trailingSlash := strings.HasSuffix(path, "/")
	for i, p := range parts {
		if p == "" || p == "." {
			if p == "." {
				if !cur.IsDir() {
					return nil, nil, "", ENOTDIR
				}
				if err := w.search(cur); err != nil {
					return nil, nil, "", err
				}
			}
			continue
		}
		if !cur.IsDir() {
			return nil, nil, "", ENOTDIR
		}
		if err := w.search(cur); err != nil {
			return nil, nil, "", err
		}
		if p == ".." {
			if u, ok := up[cur]; ok && cur != w.cross(w.Root) && cur != w.Root {
				cur, dir = u, nil
				continue
			}
			cur, dir = w.parent(cur), nil
			continue
		}
		if len(p) > 255 {
			return nil, nil, "", ENAMETOOLONG
		}
		next, err := cur.Lookup(w.Caller, p)
		if err != nil {
			return nil, nil, "", err
		}
		if next.Mounted != nil || w.Mounts != nil {
			if top := w.cross(next); top != next && top.Parent != cur && top.IsDir() {
				if up == nil {
					up = map[*Inode]*Inode{}
				}
				up[top] = cur
			}
		}
		next = w.cross(next)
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
				m, err := w.FollowMagic(next)
				if err != nil {
					return nil, nil, "", err
				}
				cur, dir = m, nil
				continue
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
	root := w.cross(w.Root)
	var parts []string
	for i := 0; i < 256 && n != root && n != w.Root; i++ {
		p := n.Parent
		if p == nil {
			break
		}
		// Mounted roots: find the mountpoint in the parent.
		name := ""
		for k, c := range p.Entries() {
			if c == n || w.cross(c) == n {
				name = k
				break
			}
		}
		if name == "" {
			break
		}
		parts = append(parts, name)
		n = w.cross(p)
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
