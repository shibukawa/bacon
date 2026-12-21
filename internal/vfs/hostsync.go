package vfs

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unsafe"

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

// lockHost is held while the entries of directories change, so that what
// is looked up first (whether a name exists, O_EXCL, mkdir) still holds
// when the entry is added or removed. For directories on the host it also
// keeps hostSync from looking meanwhile: their file system's hostMu. A
// directory in memory has a lock of its own (nsMu), as in Linux; a rename
// between two of them takes their file system's renameMu first, as Linux
// does, so that two such renames cannot move directories into each other.
// Call the result to unlock.
func lockHost(dirs ...*Inode) func() {
	var fs []*FS
	var mem []*Inode
	for _, d := range dirs {
		switch {
		case d.Host != "":
			if len(fs) == 0 || fs[0] != d.FS {
				fs = append(fs, d.FS)
			}
		case d.IsDir() && !slices.Contains(mem, d):
			mem = append(mem, d)
		}
	}
	if len(fs) == 2 && fs[0].Dev > fs[1].Dev {
		fs[0], fs[1] = fs[1], fs[0]
	}
	for _, f := range fs {
		f.hostMu.Lock()
	}
	var rename *sync.Mutex
	if len(mem) == 2 {
		if mem[0].FS == mem[1].FS && mem[0].FS != nil {
			rename = &mem[0].FS.renameMu
			rename.Lock()
		}
		// In a fixed order: an ancestor before what is below it, as Rmdir
		// locks a directory and then the one it removes (renameMu keeps
		// the tree still meanwhile); else by address, which inode
		// numbers from a restored tree need not give.
		switch {
		case dirBelow(mem[0], mem[1]):
			mem[0], mem[1] = mem[1], mem[0]
		case dirBelow(mem[1], mem[0]):
		case uintptr(unsafe.Pointer(mem[0])) > uintptr(unsafe.Pointer(mem[1])):
			mem[0], mem[1] = mem[1], mem[0]
		}
	}
	for _, d := range mem {
		d.nsMu.Lock()
	}
	return func() {
		for i := len(mem) - 1; i >= 0; i-- {
			mem[i].nsMu.Unlock()
		}
		if rename != nil {
			rename.Unlock()
		}
		// After the change: a sync that starts before it ends finds the
		// directory changed.
		for _, d := range dirs {
			if d.Host != "" && d.IsDir() {
				d.dirSynced.Store(false)
			}
		}
		for _, f := range fs {
			f.hostMu.Unlock()
		}
	}
}

// dirBelow reports whether the directory d is somewhere below a.
func dirBelow(d, a *Inode) bool {
	for i := 0; i < 4096 && d.Parent != nil && d.Parent != d; i++ {
		if d = d.Parent; d == a {
			return true
		}
	}
	return false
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
	for i, p := range parts {
		parts[i] = guestName(p)
	}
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
		host := hostName(name)
		path := filepath.Join(dir.Host, host)
		e, err := dir.FS.host.stat(path)
		if err != nil && !os.IsNotExist(err) {
			return
		}
		if err == nil && !isHostName(path, host) {
			e = nil // the file exists in another case
		}
		if s.only != "" && (e == nil || c == nil || e.kind == S_IFDIR) {
			return // an editor may be about to put a new file there
		}
		if c != nil {
			if e != nil && e.kind == c.Mode&S_IFMT && e.target == c.Target && (!c.IsReg() || c.sameHostFile(e.fi)) {
				c.setHostMeta(e.meta) // another container may have changed it
				if c.IsReg() && c.hostModified(e.state) {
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
			c.gone = true
			changes = append(changes, change{c, HostRemoved})
		}
		if e == nil {
			return
		}
		c = dir.FS.node(e)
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
		s.entry(dir, guestName(s.only))
		return
	}
	names := map[string]bool{}
	for name := range dir.Loaded() {
		names[name] = true
	}
	if _, loaded := dir.peek(""); !loaded {
		return
	}
	ents, err := dir.FS.host.names(dir.Host)
	if err != nil && !os.IsNotExist(err) {
		return
	}
	for _, name := range ents {
		names[name] = true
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
func (n *Inode) hostModified(st hostState) bool {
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
