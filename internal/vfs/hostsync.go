package vfs

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// A bind mount is read from the host once and then kept in memory. The code
// here carries later changes by Windows programs into that tree and reports
// them. It compares states instead of trusting the notifications of Windows:
// those also arrive for what guests do themselves, merge, and can get lost.

// HostEvent is a change of a bind mount that was made outside the container.
type HostEvent int

const (
	HostCreated HostEvent = iota
	HostRemoved
	HostModified // contents of a file
)

// HostNotify is told about a change of n, which is or was name in dir.
type HostNotify func(dir *Inode, name string, n *Inode, ev HostEvent)

// hostState is the state of a host file that the tree reflects.
type hostState struct {
	mtime time.Time
	size  int64
}

func stateOf(fi os.FileInfo) hostState { return hostState{fi.ModTime(), fi.Size()} }

// hostSync carries changes below root into the tree.
type hostSync struct {
	root   *Inode
	only   string // of a single bind-mounted file, or ""
	notify HostNotify
}

func newHostSync(root *Inode, only string, notify HostNotify) *hostSync {
	s := &hostSync{root: root, only: only, notify: notify}
	if only == "" {
		root.FS.hostSync.Store(s)
	}
	return s
}

// Recheck brings the entry name of the host directory n up to date now,
// instead of when the host watcher tells. A guest that found the entry
// stale, such as a file another container removed, calls it before it
// looks again.
func (n *Inode) Recheck(name string) {
	if n.Host == "" || n.FS == nil {
		return
	}
	if s := n.FS.hostSync.Load(); s != nil {
		s.entry(n, name)
	}
}

// lockHost keeps hostSync from looking while a guest changes directory
// entries on the host and in the tree. Call the result to unlock.
func lockHost(dirs ...*Inode) func() {
	var fs []*FS
	for _, d := range dirs {
		if d.Host != "" && (len(fs) == 0 || fs[0] != d.FS) {
			fs = append(fs, d.FS)
		}
	}
	if len(fs) == 2 && fs[0].Dev > fs[1].Dev {
		fs[0], fs[1] = fs[1], fs[0]
	}
	for _, f := range fs {
		f.hostMu.Lock()
	}
	return func() {
		for _, f := range fs {
			f.hostMu.Unlock()
		}
	}
}

// peek returns a child without reading the directory from the host.
func (n *Inode) peek(name string) (c *Inode, loaded bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.GenDir != nil {
		return nil, false
	}
	return n.children[name], n.loaded
}

// HasEntry reports whether name in directory n is c.
func (n *Inode) HasEntry(name string, c *Inode) bool {
	x, _ := n.peek(name)
	return x == c && c != nil
}

// Loaded returns the children that are in memory.
func (n *Inode) Loaded() map[string]*Inode {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.GenDir != nil {
		return nil
	}
	m := make(map[string]*Inode, len(n.children))
	for k, v := range n.children {
		m[k] = v
	}
	return m
}

// path handles a notification for rel, a path below the root.
func (s *hostSync) path(rel string) {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	dir := s.root
	for _, p := range parts[:len(parts)-1] {
		c, _ := dir.peek(p)
		if c == nil || !c.IsDir() {
			return // not in memory: it will be read from the host
		}
		dir = c
	}
	s.entry(dir, parts[len(parts)-1])
}

// entry brings one directory entry up to date.
func (s *hostSync) entry(dir *Inode, name string) {
	type change struct {
		n  *Inode
		ev HostEvent
	}
	var changes []change
	func() {
		defer lockHost(dir)()
		c, loaded := dir.peek(name)
		if !loaded || c != nil && c.Host == "" {
			return // unknown, or exists only in the container (a symlink)
		}
		path := filepath.Join(dir.Host, name)
		fi, err := os.Lstat(path)
		if err != nil && !os.IsNotExist(err) {
			return
		}
		if err == nil && !isHostName(path, name) {
			fi = nil // the file exists in another case
		}
		if s.only != "" && (fi == nil || c == nil || fi.IsDir()) {
			return // an editor may be about to put a new file there
		}
		if c != nil {
			if fi != nil && sameType(c, fi) && (c.IsDir() || c.sameHostFile(fi)) {
				if c.IsReg() && c.hostModified(fi) {
					changes = append(changes, change{c, HostModified})
				}
				return
			}
			if c.Mounted != nil {
				return
			}
			c.detach()
			dir.RemoveChild(name)
			c.Nlink--
			changes = append(changes, change{c, HostRemoved})
		}
		if fi == nil {
			return
		}
		if c = hostInode(path, dir.FS); c == nil {
			return
		}
		dir.SetChild(name, c)
		changes = append(changes, change{c, HostCreated})
	}()
	for _, c := range changes {
		s.notify(dir, name, c.n, c.ev)
	}
}

// all compares everything in memory with the host.
func (s *hostSync) all() { s.tree(s.root) }

func (s *hostSync) tree(dir *Inode) {
	if s.only != "" {
		s.entry(dir, s.only)
		return
	}
	names := map[string]bool{}
	for name := range dir.Loaded() {
		names[name] = true
	}
	if _, loaded := dir.peek(""); !loaded {
		return
	}
	ents, err := os.ReadDir(dir.Host)
	if err != nil && !os.IsNotExist(err) {
		return
	}
	for _, e := range ents {
		names[e.Name()] = true
	}
	for name := range names {
		s.entry(dir, name)
	}
	for _, c := range dir.Loaded() {
		if c.IsDir() && c.Host != "" {
			s.tree(c)
		}
	}
}

func sameType(c *Inode, fi os.FileInfo) bool {
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		return c.IsSymlink()
	case fi.IsDir():
		return c.IsDir()
	case fi.Mode()&os.ModeNamedPipe != 0:
		return c.Mode&S_IFMT == S_IFIFO
	}
	return c.IsReg()
}

// sameHostFile reports whether fi can stand for the same file as n. A file
// that was replaced on the host only matters if a guest still has the old one
// open; otherwise the next use of n opens the new one.
func (n *Inode) sameHostFile(fi os.FileInfo) bool {
	h, ok := n.Data.(*HostData)
	if !ok {
		return true
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.f == nil || h.users == 0 {
		return true
	}
	cur, err := h.f.Stat()
	return err != nil || os.SameFile(cur, fi)
}

// hostModified notes the state of the host file and reports whether another
// program than this container's guests wrote to it.
func (n *Inode) hostModified(fi os.FileInfo) bool {
	st := stateOf(fi)
	h, ok := n.Data.(*HostData)
	if !ok || st.size == n.host.size && st.mtime.Equal(n.host.mtime) {
		return false
	}
	// Locked for writing, so that no guest is between writing and touch.
	h.mu.Lock()
	defer h.mu.Unlock()
	n.host = st
	if !st.mtime.After(time.Unix(0, h.touched.Load())) {
		return false
	}
	if h.f != nil && h.users == 0 && !h.pinned() {
		h.close() // the name may stand for a new file
	}
	n.Mtime, n.Ctime = st.mtime, st.mtime
	return true
}
