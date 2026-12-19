// Package vfs is the container file system: an in-memory inode tree whose
// file contents come from image layer tar blobs (read-only, never
// extracted), host files (copy-up store, bind mounts) or memory (tmpfs).
// Linux metadata (mode, owner, symlinks, devices) lives in the tree, so the
// host file system's limitations (case folding, reserved names) don't leak.
package vfs

import (
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// Data is the contents of a regular file.
type Data interface {
	ReadAt(p []byte, off int64) (int, error)
	Size() int64
}

// WritableData can be modified in place.
type WritableData interface {
	Data
	WriteAt(p []byte, off int64) (int, error)
	Truncate(size int64) error
}

// Zeroer is WritableData that can make a range read as zeros (and free its
// blocks) faster than by writing zeros: fallocate's FALLOC_FL_PUNCH_HOLE and
// FALLOC_FL_ZERO_RANGE. The range lies within the file; the size stays.
type Zeroer interface {
	Zero(off, n int64) error
}

// Device is a character device implementation.
type Device interface {
	Open(flags int) (any, error) // returns a kernel file implementation
}

var inoCounter atomic.Uint64

func nextIno() uint64 { return inoCounter.Add(1) }

type Inode struct {
	mu sync.Mutex

	Ino   uint64
	Mode  uint32
	UID   uint32
	GID   uint32
	Rdev  uint64
	Nlink uint32
	Atime time.Time
	Mtime time.Time
	Ctime time.Time

	Parent   *Inode            // directories
	children map[string]*Inode // directories
	loaded   bool
	Mounted  *Inode // root of a file system mounted here

	Target string // symlinks
	Data   Data   // regular files
	Dev    Device // character devices
	Xattr  map[string][]byte

	Host string // backing host path (bind mounts); "" for virtual nodes
	FS   *FS
	host hostState // of a regular file in a bind mount, as last seen
	// Proc nodes generate their content and children dynamically.
	Gen     func() []byte
	GenDir  func() map[string]*Inode
	GenLink func() string
	Pipe    any // FIFO state, owned by the kernel
	Locks   any // flock and record locks, owned by the kernel
	Socket  any // bound unix socket

	// SelfLink makes a symlink point at the calling process (/proc/self), or
	// with Target "task" at the calling thread (/proc/thread-self).
	SelfLink bool
	// Magic resolves a "magic" symlink (/proc/pid/fd/N, exe, cwd) to the
	// object itself rather than its textual target.
	Magic func() *Inode
	// Guard, if set, must allow the caller to follow or read a magic link,
	// or to open a generated file.
	Guard func(Caller) error
	// FileRef is an open file this inode stands for (magic fd links).
	FileRef any
}

func (n *Inode) IsDir() bool     { return n.Mode&S_IFMT == S_IFDIR }
func (n *Inode) IsSymlink() bool { return n.Mode&S_IFMT == S_IFLNK }
func (n *Inode) IsReg() bool     { return n.Mode&S_IFMT == S_IFREG }

// FileMode converts a Linux mode to the mode of Go: the kind of the file, the
// permission bits and setuid, setgid and sticky.
func FileMode(m uint32) os.FileMode {
	g := os.FileMode(m & 0o777)
	switch m & S_IFMT {
	case S_IFDIR:
		g |= os.ModeDir
	case S_IFLNK:
		g |= os.ModeSymlink
	case S_IFCHR:
		g |= os.ModeDevice | os.ModeCharDevice
	case S_IFBLK:
		g |= os.ModeDevice
	case S_IFIFO:
		g |= os.ModeNamedPipe
	case S_IFSOCK:
		g |= os.ModeSocket
	}
	if m&0o4000 != 0 {
		g |= os.ModeSetuid
	}
	if m&0o2000 != 0 {
		g |= os.ModeSetgid
	}
	if m&0o1000 != 0 {
		g |= os.ModeSticky
	}
	return g
}

// FS holds per-file-system state: where copied-up files go.
type FS struct {
	Upper string // host directory for new/copied-up files ("" = memory)
	seq   atomic.Uint64
	Dev   uint64
	// ReadOnly rejects changes with EROFS (read-only bind mounts). Set it
	// before the file system is mounted.
	ReadOnly bool
	// HostPerm is the mode that files and directories of the host appear with
	// until the container changes it; 0 means 0755. See ShareHost.
	HostPerm uint32
	// Limit is how many bytes the files of a file system in memory may hold
	// (the size of a tmpfs), 0 for no limit. Writes beyond it fail with
	// ENOSPC. Root is the top directory, by which the bytes are counted. Set
	// both before the file system is used.
	Limit int64
	Root  *Inode
	// Meta, if set, keeps the owners and modes of the files of a host
	// directory (a volume) across mounts. Set it before the directory is used.
	Meta *VolumeMeta

	used atomic.Int64 // an estimate; see reserve

	mu   sync.Mutex
	open map[*HostData]struct{} // open files in Upper

	hostMu   sync.Mutex               // see lockHost
	hostSync atomic.Pointer[hostSync] // of the bind mount, for Recheck
}

// CloseFiles closes the host files backing fs. They are reopened on use, so
// the tree stays valid until the Upper directory is deleted.
func (fs *FS) CloseFiles() {
	fs.mu.Lock()
	open := fs.open
	fs.open = nil
	fs.mu.Unlock()
	for h := range open {
		h.Close()
	}
}

// RemoveFiles deletes the open host files backing fs; the tree must not be
// in use anymore. A file is deleted before it is closed, because closing a
// written file that still exists takes longer.
func (fs *FS) RemoveFiles() {
	fs.mu.Lock()
	open := fs.open
	fs.open = nil
	fs.mu.Unlock()
	for h := range open {
		h.remove()
	}
}

func (fs *FS) track(h *HostData) {
	fs.mu.Lock()
	if fs.open == nil {
		fs.open = map[*HostData]struct{}{}
	}
	fs.open[h] = struct{}{}
	fs.mu.Unlock()
}

// ReadOnly reports whether n is on a read-only file system.
func (n *Inode) ReadOnly() bool { return n.FS != nil && n.FS.ReadOnly }

var devCounter atomic.Uint64

func NewFS(upper string) *FS {
	return &FS{Upper: upper, Dev: 0x800 + devCounter.Add(1)}
}

// newData allocates storage for a new regular file.
func (fs *FS) newData() (WritableData, error) {
	if fs == nil || fs.Upper == "" {
		if fs != nil && fs.Limit > 0 {
			return &MemData{fs: fs}, nil
		}
		return &MemData{}, nil
	}
	id := fs.seq.Add(1)
	p := filepath.Join(fs.Upper, "f"+strconv.FormatUint(id, 36))
	f, err := openHost(p, os.O_RDWR|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return nil, EIO
	}
	h := &HostData{f: f, Path: p, writable: true, private: true, fs: fs}
	fs.track(h)
	return h, nil
}

func NewInode(fs *FS, mode uint32) *Inode {
	now := time.Now()
	n := &Inode{Ino: nextIno(), Mode: mode, Nlink: 1, Atime: now, Mtime: now, Ctime: now, FS: fs}
	if n.IsDir() {
		n.children = map[string]*Inode{}
		n.loaded = true
		n.Nlink = 2
	}
	return n
}

// NewDir creates a root directory for a new file system.
func NewDir(fs *FS, perm uint32) *Inode {
	d := NewInode(fs, S_IFDIR|perm)
	d.Parent = d
	return d
}

func (n *Inode) load() {
	if n.GenDir != nil {
		// Regenerated on every access.
		n.children = n.GenDir()
		for _, c := range n.children {
			if c.Parent == nil {
				c.Parent = n
			}
		}
		return
	}
	if n.loaded {
		return
	}
	n.loaded = true
	if n.children == nil {
		n.children = map[string]*Inode{}
	}
	if n.Host == "" {
		return
	}
	ents, err := os.ReadDir(n.Host)
	if err != nil {
		return
	}
	for _, e := range ents {
		c := hostInode(filepath.Join(n.Host, e.Name()), n.FS)
		if c == nil {
			continue
		}
		if c.IsDir() {
			c.Parent = n
		}
		n.children[e.Name()] = c
	}
}

// hostInode creates a node mirroring a host path.
func hostInode(path string, fs *FS) *Inode {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil
	}
	perm := uint32(0o755)
	if fs.HostPerm != 0 {
		perm = fs.HostPerm
	}
	var n *Inode
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		t, err := os.Readlink(path)
		if err != nil {
			return nil
		}
		n = NewInode(fs, S_IFLNK|0o777)
		n.Target = filepath.ToSlash(t)
	case fi.IsDir():
		n = NewInode(fs, S_IFDIR|perm)
		n.loaded = false
	case fi.Mode()&os.ModeNamedPipe != 0:
		n = NewInode(fs, S_IFIFO|perm)
	default:
		n = NewInode(fs, S_IFREG|perm)
		n.Data = &HostData{Path: path, size: fi.Size()}
		n.host = stateOf(fi)
	}
	n.Host = path
	n.Mtime, n.Atime, n.Ctime = fi.ModTime(), fi.ModTime(), fi.ModTime()
	if fs.Meta != nil {
		fs.Meta.apply(n)
	}
	return n
}

// NewHostDir returns a directory node mirroring a host directory (bind mount).
// A symbolic link to one is followed, as Docker does: what is mounted is the
// directory, not a link whose target would be looked up in the container
// (/tmp on macOS is one, to private/tmp).
func NewHostDir(path string) (*Inode, error) {
	path = Resolve(path)
	fi, err := os.Stat(path)
	if err != nil || !fi.IsDir() {
		return nil, ENOENT
	}
	n := hostInode(path, NewFS(""))
	n.Parent = n
	return n, nil
}

// Resolve follows the symbolic links in a host path, or returns it as it is
// if that fails.
func Resolve(path string) string {
	if p, err := filepath.EvalSymlinks(path); err == nil {
		return p
	}
	return path
}

// ShareHost lets all users of the container write to the host directory n and
// what is in it. Windows files have no Linux owner, so any other mode would
// lock out everyone but root. Call it before the directory is used.
func (n *Inode) ShareHost() {
	n.FS.HostPerm = 0o777
	n.Mode |= 0o777
}

// Child looks up one name in a directory (no mount crossing).
func (n *Inode) Child(name string) *Inode {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.load()
	return n.children[name]
}

// Names returns sorted child names.
func (n *Inode) Names() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.load()
	out := make([]string, 0, len(n.children))
	for k := range n.children {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Entries returns a snapshot of children.
func (n *Inode) Entries() map[string]*Inode {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.load()
	m := make(map[string]*Inode, len(n.children))
	for k, v := range n.children {
		m[k] = v
	}
	return m
}

// SetChild inserts or replaces a child (used by image import and mknod).
func (n *Inode) SetChild(name string, c *Inode) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.load()
	if old := n.children[name]; old != nil && old.IsDir() {
		n.Nlink--
	}
	n.children[name] = c
	if c.IsDir() {
		c.Parent = n
		n.Nlink++
	}
	n.Mtime = time.Now()
	n.Ctime = n.Mtime
}

// RemoveChild deletes a child entry.
func (n *Inode) RemoveChild(name string) *Inode {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.load()
	c := n.children[name]
	if c == nil {
		return nil
	}
	delete(n.children, name)
	if c.IsDir() {
		n.Nlink--
	}
	n.Mtime = time.Now()
	n.Ctime = n.Mtime
	return c
}

// Size returns the file size.
func (n *Inode) Size() int64 {
	switch {
	case n.Data != nil:
		return n.Data.Size()
	case n.IsSymlink():
		return int64(len(n.Link()))
	case n.Gen != nil:
		return 0
	case n.IsDir():
		return 4096
	}
	return 0
}

// Link returns a symlink target.
func (n *Inode) Link() string {
	if n.GenLink != nil {
		return n.GenLink()
	}
	return n.Target
}

// Contents returns the file's current data, which Writable may replace.
func (n *Inode) Contents() Data {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.Data
}

// Writable makes the file's data writable, copying it up if needed.
func (n *Inode) Writable() (WritableData, error) {
	if n.ReadOnly() {
		return nil, EROFS
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if w, ok := n.Data.(WritableData); ok {
		return w, nil
	}
	if n.Data == nil {
		return nil, EINVAL
	}
	fs := n.FS
	w, err := fs.newData()
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 1<<20)
	var off int64
	for {
		k, err := n.Data.ReadAt(buf, off)
		if k > 0 {
			w.WriteAt(buf[:k], off)
			off += int64(k)
		}
		if err != nil || k == 0 {
			break
		}
	}
	n.Data = w
	return w, nil
}

// Create makes a new child of type mode in directory n.
func (n *Inode) Create(name string, mode uint32, uid, gid uint32) (*Inode, error) {
	if !n.IsDir() {
		return nil, ENOTDIR
	}
	defer lockHost(n)()
	if n.GenDir != nil || n.Gen != nil {
		return nil, EACCES
	}
	if n.Child(name) != nil {
		return nil, EEXIST
	}
	if n.ReadOnly() {
		return nil, EROFS
	}
	c := NewInode(n.FS, mode)
	c.UID, c.GID = uid, gid
	switch mode & S_IFMT {
	case S_IFREG:
		if n.Host != "" {
			p := filepath.Join(n.Host, name)
			f, err := openHost(p, os.O_RDWR|os.O_CREATE|os.O_EXCL)
			if err != nil {
				if os.IsExist(err) {
					// Another container or a host program made it since
					// the directory was read; the host watcher may not have
					// told yet. Take it in, so an open without O_EXCL finds
					// it when it tries again.
					if h := hostInode(p, n.FS); h != nil {
						n.SetChild(name, h)
					}
				}
				return nil, hostErr(err)
			}
			c.Data = newHostData(f, p)
			c.Host = p
		} else {
			d, err := n.FS.newData()
			if err != nil {
				return nil, err
			}
			c.Data = d
		}
	case S_IFDIR:
		if n.Host != "" {
			p := filepath.Join(n.Host, name)
			if err := os.Mkdir(p, 0o755); err != nil {
				return nil, hostErr(err)
			}
			c.Host = p
		}
	default:
		if n.Host != "" {
			p := filepath.Join(n.Host, name)
			ok, err := createHostSpecial(c, p, mode)
			if err != nil {
				return nil, err
			}
			if ok {
				c.Host = p
			}
		}
	}
	n.SetChild(name, c)
	return c, nil
}

// Unlink removes a non-directory child.
func (n *Inode) Unlink(name string) error {
	defer lockHost(n)()
	c := n.Child(name)
	if c == nil {
		return ENOENT
	}
	if c.IsDir() {
		return EISDIR
	}
	if n.ReadOnly() {
		return EROFS
	}
	if c.Host != "" && n.Host != "" {
		undo := c.detach()
		if err := os.Remove(c.Host); err != nil {
			undo()
			return hostErr(err)
		}
	}
	n.RemoveChild(name)
	c.mu.Lock()
	c.Nlink--
	c.Ctime = time.Now()
	c.mu.Unlock()
	return nil
}

// Rmdir removes an empty directory child.
func (n *Inode) Rmdir(name string) error {
	defer lockHost(n)()
	c := n.Child(name)
	if c == nil {
		return ENOENT
	}
	if !c.IsDir() {
		return ENOTDIR
	}
	if n.ReadOnly() {
		return EROFS
	}
	if len(c.Names()) != 0 {
		return ENOTEMPTY
	}
	if c.Mounted != nil {
		return EBUSY
	}
	if c.Host != "" && n.Host != "" {
		if err := os.Remove(c.Host); err != nil {
			return hostErr(err)
		}
	}
	n.RemoveChild(name)
	return nil
}

// Rename moves src/oldName to dst/newName.
func Rename(src *Inode, oldName string, dst *Inode, newName string) error {
	defer lockHost(src, dst)()
	c := src.Child(oldName)
	if c == nil {
		return ENOENT
	}
	if src.ReadOnly() || dst.ReadOnly() {
		return EROFS
	}
	if (src.Host != "") != (dst.Host != "") || (src.Host == "" && src.FS != dst.FS) {
		return EXDEV
	}
	if old := dst.Child(newName); old != nil {
		if old == c {
			return nil
		}
		if old.IsDir() {
			if !c.IsDir() {
				return EISDIR
			}
			if len(old.Names()) != 0 {
				return ENOTEMPTY
			}
		} else if c.IsDir() {
			return ENOTDIR
		}
	}
	// Refuse moving a directory into itself.
	if c.IsDir() {
		for p := dst; ; p = p.Parent {
			if p == c {
				return EINVAL
			}
			if p.Parent == p || p.Parent == nil {
				break
			}
		}
	}
	if src.Host != "" {
		np := filepath.Join(dst.Host, newName)
		// Only for a real target: when just the case of the name changes,
		// np is the source itself.
		if old := dst.Child(newName); old != nil {
			undo := old.detach()
			if err := os.Remove(np); err != nil && !os.IsNotExist(err) {
				undo()
				return hostErr(err)
			}
		}
		// A node only in the tree (a socket, or a symbolic link on Windows)
		// has nothing to move.
		if c.Host != "" {
			old := c.Host
			if err := moveHost(c, np); err != nil {
				return hostErr(err)
			}
			if m := c.FS.Meta; m != nil {
				m.moved(old, np)
			}
		}
	}
	src.RemoveChild(oldName)
	dst.SetChild(newName, c)
	return nil
}

// moveHostMu serializes moveHost, which locks many files at once.
var moveHostMu sync.Mutex

// moveHost renames the host file or directory behind n to path and updates
// the loaded nodes below it. Windows refuses to rename a directory while a
// file below it is open, so such files are closed and opened again; they stay
// locked in between and guests using them only wait.
func moveHost(n *Inode, path string) error {
	moveHostMu.Lock()
	defer moveHostMu.Unlock()
	old := n.Host
	nodes := map[*Inode]bool{} // a hard link can appear more than once
	var walk func(*Inode)
	walk = func(c *Inode) {
		if nodes[c] || c != n && !strings.HasPrefix(c.Host, old+string(filepath.Separator)) {
			return
		}
		nodes[c] = true
		c.mu.Lock()
		children := make([]*Inode, 0, len(c.children))
		for _, x := range c.children {
			children = append(children, x)
		}
		c.mu.Unlock()
		for _, x := range children {
			walk(x)
		}
	}
	walk(n)

	for c := range nodes {
		h, ok := c.Data.(*HostData)
		if !ok {
			continue
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if n.IsDir() && h.f != nil {
			w := h.writable
			h.close()
			// On failure the next use tries again and reports the error.
			defer h.open(w)
		}
	}
	if err := os.Rename(old, path); err != nil {
		return err
	}
	for c := range nodes {
		c.Host = path + c.Host[len(old):]
		if h, ok := c.Data.(*HostData); ok {
			h.Path = c.Host
		}
	}
	return nil
}

func hostErr(err error) error {
	switch {
	case os.IsNotExist(err):
		return ENOENT
	case os.IsExist(err):
		return EEXIST
	case os.IsPermission(err):
		return EACCES
	case isSharingViolation(err):
		return EBUSY
	}
	return EIO
}

// ---- Data implementations ----

// MemData is an in-memory file (tmpfs).
type MemData struct {
	mu  sync.RWMutex
	buf []byte
	fs  *FS // for its Limit; nil without one
}

// Usage counts the bytes of the files of fs below its Root.
func (fs *FS) Usage() int64 {
	if fs.Root == nil {
		return fs.used.Load()
	}
	var n int64
	var walk func(d *Inode)
	walk = func(d *Inode) {
		for _, c := range d.Entries() {
			switch {
			case c.FS != fs:
			case c.IsDir():
				walk(c)
			case c.IsReg():
				n += c.Size()
			}
		}
	}
	walk(fs.Root)
	return n
}

// reserve accounts for n more bytes, or fails if they would exceed the limit.
// Files that were removed are only noticed by counting again, which is done
// when the estimate is over the limit.
func (fs *FS) reserve(n int64) error {
	if fs.used.Add(n) <= fs.Limit {
		return nil
	}
	used := fs.Usage()
	if used+n > fs.Limit {
		fs.used.Store(used)
		return ENOSPC
	}
	fs.used.Store(used + n)
	return nil
}

// grow reserves the bytes that a write or truncation to size end adds.
func (m *MemData) grow(end int64) error {
	if m.fs == nil {
		return nil
	}
	if d := end - m.Size(); d > 0 {
		return m.fs.reserve(d)
	}
	return nil
}

func (m *MemData) ReadAt(p []byte, off int64) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if off >= int64(len(m.buf)) {
		return 0, io.EOF
	}
	n := copy(p, m.buf[off:])
	return n, nil
}

func (m *MemData) WriteAt(p []byte, off int64) (int, error) {
	if err := m.grow(off + int64(len(p))); err != nil {
		return 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if end := off + int64(len(p)); end > int64(len(m.buf)) {
		if end > int64(cap(m.buf)) {
			nb := make([]byte, end, max(end, 2*int64(cap(m.buf))))
			copy(nb, m.buf)
			m.buf = nb
		} else {
			m.buf = m.buf[:end]
		}
	}
	copy(m.buf[off:], p)
	return len(p), nil
}

func (m *MemData) Size() int64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return int64(len(m.buf))
}

func (m *MemData) Truncate(size int64) error {
	if err := m.grow(size); err != nil {
		return err
	}
	if m.fs != nil {
		if d := m.Size() - size; d > 0 {
			m.fs.used.Add(-d)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if size <= int64(len(m.buf)) {
		clear(m.buf[size:]) // growing again must expose zeros
		m.buf = m.buf[:size]
	} else {
		nb := make([]byte, size)
		copy(nb, m.buf)
		m.buf = nb
	}
	return nil
}

func (m *MemData) Zero(off, n int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if off < int64(len(m.buf)) {
		clear(m.buf[off:min(off+n, int64(len(m.buf)))])
	}
	return nil
}

// BlobData is a byte range of a shared read-only blob (a layer tar).
type BlobData struct {
	R   io.ReaderAt
	Off int64
	N   int64
	// Layer identifies the immutable layer R is (0: unknown), so that its
	// pages can be shared by containers (see pcache).
	Layer uint64
}

func (b *BlobData) ReadAt(p []byte, off int64) (int, error) {
	if off >= b.N {
		return 0, io.EOF
	}
	if rem := b.N - off; int64(len(p)) > rem {
		p = p[:rem]
	}
	return b.R.ReadAt(p, b.Off+off)
}

func (b *BlobData) Size() int64 { return b.N }
