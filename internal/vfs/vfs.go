// Package vfs is the container file system: an in-memory inode tree whose
// file contents come from image layer tar blobs (read-only, never
// extracted), host files (copy-up store, bind mounts) or memory (tmpfs).
// Linux metadata (mode, owner, symlinks, devices) lives in the tree, so the
// host file system's limitations (case folding, reserved names) don't leak.
package vfs

import (
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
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

// Device is a character device implementation.
type Device interface {
	Open(flags int) (any, error) // returns a kernel file implementation
}

var inoCounter atomic.Uint64

// treeGen changes whenever a directory gets another name: it is added,
// removed or replaced in its parent, or a file system is mounted on it or
// taken off. A path found for a directory (Walker.Path) stays right while
// it is the same.
var treeGen atomic.Uint64

// TreeGen returns the generation of the directory tree.
func TreeGen() uint64 { return treeGen.Load() }

func nextIno() uint64 { return inoCounter.Add(1) }

type Inode struct {
	mu sync.Mutex
	// writeCount is Linux's i_writecount: the files open to write it, or
	// less than 0, the programs that run it, which may not be written.
	writeCount atomic.Int32
	// opens counts the open files of a regular file, for leases.
	opens atomic.Int32
	// Leases are the kernel's leases on the file (F_SETLEASE); nil: none.
	Leases any
	// nsMu is held while the entries of a directory in memory change
	// (lockHost): a name looked up and then added or removed must be the
	// same in between.
	nsMu sync.Mutex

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
	// Attrs are the inode flags and the project of FS_IOC_GETFLAGS and
	// FS_IOC_FSGETXATTR, kept in memory: bacon keeps no quotas.
	Attrs InodeAttrs
	// Seals are a memfd's (F_ADD_SEALS: F_SEAL_*), for files that take
	// them (Sealable); others have none.
	Seals    atomic.Uint32
	Sealable bool

	Host string // backing host path (bind mounts); "" for virtual nodes
	FS   *FS
	// Remote is the state of a file of a Remote file system (FS.Remote).
	Remote RemoteNode
	// Of a file in a bind mount:
	host     hostState // of a regular file, as last seen
	hostMode bool      // the mode is stored on the host
	hostMeta bool      // the mode and the owner are, as they are here
	// dirSynced is set when a directory of the host is synced, and
	// cleared when its entries change (lockHost).
	dirSynced atomic.Bool
	gone      bool // Host does not name it any more; of a directory: it was removed

	// Proc nodes generate their content and children dynamically.
	Gen     func() []byte
	GenDir  func() map[string]*Inode
	GenLink func() string
	// Put, if set, takes what is written to a generated file (Gen); without
	// it writes are accepted and ignored.
	Put    func([]byte) error
	Pipe   any // FIFO state, owned by the kernel
	Socket any // bound unix socket

	// GenChild makes the entry of a name that a directory does not list,
	// or returns nil: for directories of which any name may be asked.
	GenChild func(name string) *Inode
	// GenLookup, of a directory with GenDir, makes the entry of one name
	// without making the others (/proc: each lookup made the directories of
	// all processes); ok false leaves it to GenDir.
	GenLookup func(name string) (c *Inode, ok bool)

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
	// Shared is set once the kernel has a page cache object for the file
	// (a MAP_SHARED mapping), so that reads and writes of other files need
	// not look for one.
	Shared atomic.Bool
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
	// Limit is the size of a file system in memory (tmpfs size=), in bytes;
	// 0: none. Writes beyond it fail with ENOSPC. Root is the directory by
	// which it counts (Usage); set both before files are made.
	Limit int64
	Root  *Inode
	used  atomic.Int64 // estimate of the bytes in it, see reserve

	mu   sync.Mutex
	open map[*HostData]struct{} // open files in Upper

	host     *hostRoot                // of a bind mount
	hostMu   sync.Mutex               // see lockHost
	renameMu sync.Mutex               // renames between two directories in memory, see lockHost
	hostSync atomic.Pointer[hostSync] // of the watcher of the bind mount, for Recheck

	// Remote, if set, serves the files (FUSE): see Remote.
	Remote Remote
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
	if fs != nil && fs.Upper == "" && fs.Limit > 0 {
		return &MemData{fs: fs}, nil
	}
	if fs == nil || fs.Upper == "" {
		return &MemData{}, nil
	}
	id := fs.seq.Add(1)
	p := filepath.Join(fs.Upper, "f"+strconv.FormatUint(id, 36))
	f, err := openHost(p, os.O_RDWR|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return nil, hostErr(err) // the host out of descriptors: ENFILE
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
	ents, err := n.FS.host.readDir(n.Host)
	if err != nil {
		return
	}
	for i := range ents {
		if _, ok := n.children[ents[i].name]; ok {
			continue // looked up before (HostChild), and maybe in use
		}
		c := n.FS.node(&ents[i])
		if c.IsDir() {
			c.Parent = n
			n.Nlink++
		}
		n.children[ents[i].name] = c
	}
}

// NewHostDir returns a directory node mirroring a host directory (bind mount).
// A symbolic link to one is followed, as Docker does: what is mounted is the
// directory, not a link whose target would be looked up in the container
// (/tmp on macOS is one, to private/tmp).
func NewHostDir(path string) (*Inode, error) {
	path = Resolve(path)
	fi, err := StatHost(path)
	if err != nil || !fi.IsDir() {
		return nil, ENOENT
	}
	f := NewFS("")
	f.host = openHostRoot(path)
	e, err := f.host.stat(path)
	if err != nil {
		return nil, ENOENT
	}
	n := f.node(e)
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
// what is in it, except for files that a container gave a mode. Windows files
// have no Linux owner, so any other mode would lock out everyone but root.
// Call it before the directory is used.
func (n *Inode) ShareHost() {
	n.FS.HostPerm = 0o777
	if !n.hostMode {
		n.Mode |= 0o777
	}
}

// HostChild looks up one name of the host directory n without listing it. A
// confined container process may read a file that it binds, but not the
// directory that has it, so Child finds nothing there (single-file binds).
func (n *Inode) HostChild(name string) *Inode {
	n.mu.Lock()
	defer n.mu.Unlock()
	if c := n.children[name]; c != nil || n.Host == "" {
		return c
	}
	e, err := n.FS.host.stat(filepath.Join(n.Host, name))
	if err != nil {
		return nil
	}
	c := n.FS.node(e)
	if c.IsDir() {
		c.Parent = n
		n.Nlink++
	}
	if n.children == nil {
		n.children = map[string]*Inode{}
	}
	n.children[e.name] = c
	return c
}

// Child looks up one name in a directory (no mount crossing).
func (n *Inode) Child(name string) *Inode {
	if r := n.remote(); r != nil && n.IsDir() {
		c, _ := r.Lookup(nil, n, name)
		return c
	}
	if look := n.GenLookup; look != nil {
		if c, ok := look(name); ok {
			if c != nil && c.Parent == nil {
				c.Parent = n
			}
			return c
		}
	}
	n.mu.Lock()
	n.load()
	c := n.children[name]
	gen := n.GenChild
	n.mu.Unlock()
	if c == nil && gen != nil {
		if c = gen(name); c != nil && c.Parent == nil {
			c.Parent = n
		}
	}
	return c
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
		treeGen.Add(1)
	}
	n.children[name] = c
	if c.IsDir() {
		treeGen.Add(1)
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
		treeGen.Add(1)
	}
	n.Mtime = time.Now()
	n.Ctime = n.Mtime
	return c
}

// Size returns the file size.
func (n *Inode) Size() int64 {
	switch {
	case n.Remote != nil:
		return n.Remote.Size()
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
func (n *Inode) Writable() (WritableData, error) { return n.writable(true) }

// WritableEmpty is Writable for a file that is about to be truncated to
// nothing (O_TRUNC): what an image layer has of it is not copied.
func (n *Inode) WritableEmpty() (WritableData, error) { return n.writable(false) }

func (n *Inode) writable(keep bool) (WritableData, error) {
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
	if !keep {
		n.Data = w
		return w, nil
	}
	buf := make([]byte, 1<<20)
	var off int64
	for {
		k, err := n.Data.ReadAt(buf, off)
		if k > 0 {
			if _, err := w.WriteAt(buf[:k], off); err != nil {
				// A full disk, say: the file stays as it was.
				if h, ok := w.(*HostData); ok {
					h.drop()
				}
				if e, ok := err.(Errno); ok {
					return nil, e
				}
				return nil, hostErr(err)
			}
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
	return n.create(name, mode, uid, gid, "")
}

func (n *Inode) create(name string, mode, uid, gid uint32, target string) (*Inode, error) {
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
	if n.gone {
		return nil, ENOENT // as in Linux: nothing is made in a removed directory
	}
	c := NewInode(n.FS, mode)
	c.UID, c.GID, c.Target = uid, gid, target
	if n.Host != "" {
		if err := n.makeHost(c, name); err != nil {
			return nil, err
		}
	} else if c.IsReg() {
		d, err := n.FS.newData()
		if err != nil {
			return nil, err
		}
		c.Data = d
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
		if err := n.FS.host.remove(c.Host); err != nil {
			undo()
			return hostErr(err)
		}
		c.gone = true
	}
	n.RemoveChild(name)
	c.unlinked()
	return nil
}

// unlinked is called after the non-directory c lost a name. A file of the
// writable layer that nothing reaches any more (no name, open file or
// mapping) is deleted from the host there and then; it would stay open,
// and on the disk, until the container stopped.
func (c *Inode) unlinked() {
	c.mu.Lock()
	c.Nlink--
	c.Ctime = time.Now()
	gone := c.Nlink == 0
	d := c.Data
	c.mu.Unlock()
	if h, ok := d.(*HostData); ok && gone && h.private {
		h.orphan()
	}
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
	if c.Host == "" {
		// Nothing may be made in it until it is gone. (On the host, the
		// host refuses to remove a directory that is not empty.)
		c.nsMu.Lock()
		defer c.nsMu.Unlock()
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
		if err := n.FS.host.remove(c.Host); err != nil {
			return hostErr(err)
		}
	}
	c.gone = true
	n.RemoveChild(name)
	return nil
}

// Rename moves src/oldName to dst/newName.
func Rename(src *Inode, oldName string, dst *Inode, newName string) error {
	return rename(src, oldName, dst, newName, false)
}

// RenameNoReplace is Rename that fails with EEXIST if dst/newName exists
// (RENAME_NOREPLACE): which is decided with the directories locked.
func RenameNoReplace(src *Inode, oldName string, dst *Inode, newName string) error {
	return rename(src, oldName, dst, newName, true)
}

func rename(src *Inode, oldName string, dst *Inode, newName string, noReplace bool) error {
	defer lockHost(src, dst)()
	c := src.Child(oldName)
	if c == nil {
		return ENOENT
	}
	if noReplace && dst.Child(newName) != nil {
		return EEXIST
	}
	if dst.gone {
		return ENOENT
	}
	if src.ReadOnly() || dst.ReadOnly() {
		return EROFS
	}
	if src.FS != dst.FS {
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
		np := filepath.Join(dst.Host, hostName(newName))
		// Only for a real target: when just the case of the name changes,
		// np is the source itself.
		if old := dst.Child(newName); old != nil {
			undo := old.detach()
			if err := src.FS.host.remove(np); err != nil && !os.IsNotExist(err) {
				undo()
				return hostErr(err)
			}
			old.gone = true
		}
		if err := moveHost(c, np); err != nil {
			return hostErr(err)
		}
	}
	old := dst.Child(newName)
	src.RemoveChild(oldName)
	dst.SetChild(newName, c)
	if old != nil && !old.IsDir() {
		old.unlinked() // replaced
	}
	return nil
}

// moveHostMu serializes moveHost, which locks many files at once.
var moveHostMu sync.Mutex

// moveHost renames the host file or directory behind n to path and updates
// the loaded nodes below it. Windows refuses to rename a directory while a
// file below it is open, so such files are closed and opened again; they stay
// locked in between and guests using them only wait.
func moveHost(n *Inode, path string) error {
	if n.Host == "" {
		return nil // only in the container
	}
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
	if err := n.FS.host.rename(old, path); err != nil {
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
	if e := HostErrno(err); e != nil {
		return e // disk full, out of descriptors...: not an I/O error
	}
	return EIO
}

// ---- Data implementations ----

// memChunk is the size of the pieces that MemData keeps its contents in.
const memChunk = 64 << 10

// MemData is an in-memory file (tmpfs, memfd). It is sparse: holes take no
// memory, as programs make files far larger than what they write (.NET makes a
// memfd of 2 TB for the code that it compiles).
type MemData struct {
	mu   sync.RWMutex
	size int64
	// chunks has the contents by offset/memChunk. A chunk may be shorter than
	// memChunk; what it lacks, like a chunk that is missing, reads as zeros.
	// None has anything after size.
	chunks map[int64][]byte
	fs     *FS // whose Limit it counts toward; nil: none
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

// grow reserves the bytes that a write or truncation to size end adds. The
// caller does not hold m.mu, which counting the files (Usage) takes.
func (m *MemData) grow(end int64) error {
	if m.fs == nil {
		return nil
	}
	if d := end - m.Size(); d > 0 {
		return m.fs.reserve(d)
	}
	return nil
}

// newMemData returns a file with the contents b, which it does not keep.
func newMemData(b []byte) *MemData {
	m := &MemData{}
	m.WriteAt(b, 0)
	return m
}

func (m *MemData) ReadAt(p []byte, off int64) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if off >= m.size {
		return 0, io.EOF
	}
	p = p[:min(int64(len(p)), m.size-off)]
	for n := 0; n < len(p); {
		at := off + int64(n)
		in := int(at % memChunk)
		dst := p[n:min(len(p), n+memChunk-in)]
		c := m.chunks[at/memChunk]
		clear(dst[copy(dst, c[min(in, len(c)):]):])
		n += len(dst)
	}
	return len(p), nil
}

func (m *MemData) WriteAt(p []byte, off int64) (int, error) {
	if err := m.grow(off + int64(len(p))); err != nil {
		return 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.chunks == nil {
		m.chunks = map[int64][]byte{}
	}
	for n := 0; n < len(p); {
		at := off + int64(n)
		in := int(at % memChunk)
		src := p[n:min(len(p), n+memChunk-in)]
		c := m.chunks[at/memChunk]
		if end := in + len(src); end > len(c) {
			if end > cap(c) {
				c = append(make([]byte, 0, min(memChunk, max(end, 2*cap(c)))), c...)
			}
			c = c[:end] // zero up to here: see Truncate
			m.chunks[at/memChunk] = c
		}
		n += copy(c[in:], src)
	}
	if len(p) > 0 {
		m.size = max(m.size, off+int64(len(p)))
	}
	return len(p), nil
}

func (m *MemData) Size() int64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.size
}

func (m *MemData) Truncate(size int64) error {
	if err := m.grow(size); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if size < m.size {
		last, in := size/memChunk, size%memChunk
		for i, c := range m.chunks {
			if i > last || i == last && in == 0 {
				delete(m.chunks, i)
			} else if i == last && int64(len(c)) > in {
				clear(c[in:]) // growing again must expose zeros
				m.chunks[i] = c[:in]
			}
		}
	}
	m.size = size
	return nil
}

// each calls fn for the pieces of the contents in order, without the holes.
// The caller holds mu.
func (m *MemData) each(fn func(off int64, b []byte) error) error {
	for _, i := range slices.Sorted(maps.Keys(m.chunks)) {
		if err := fn(i*memChunk, m.chunks[i]); err != nil {
			return err
		}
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

// GetWrite notes a file open to write n: ETXTBSY while a program runs it.
func (n *Inode) GetWrite() error {
	for {
		v := n.writeCount.Load()
		if v < 0 {
			return ETXTBSY
		}
		if n.writeCount.CompareAndSwap(v, v+1) {
			return nil
		}
	}
}

// PutWrite undoes GetWrite.
func (n *Inode) PutWrite() { n.writeCount.Add(-1) }

// DenyWrite notes a program that runs n: ETXTBSY while a file is open to
// write it.
func (n *Inode) DenyWrite() error {
	for {
		v := n.writeCount.Load()
		if v > 0 {
			return ETXTBSY
		}
		if n.writeCount.CompareAndSwap(v, v-1) {
			return nil
		}
	}
}

// AllowWrite undoes DenyWrite.
func (n *Inode) AllowWrite() { n.writeCount.Add(1) }

// NoteOpen counts an open file of n; the release that it returns undoes it.
func (n *Inode) NoteOpen() (release func()) {
	n.opens.Add(1)
	return func() { n.opens.Add(-1) }
}

// Opens is how many files are open on n (NoteOpen).
func (n *Inode) Opens() int { return int(n.opens.Load()) }

// Writers is how many files are open to write n (GetWrite), 0 while it runs.
func (n *Inode) Writers() int { return max(0, int(n.writeCount.Load())) }

// InodeAttrs are an inode's flags (FS_*_FL) and the project of its quota,
// as ext4 has them.
type InodeAttrs struct {
	Flags  uint32
	ProjID uint32
}

// GetAttrs returns n's flags and project.
func (n *Inode) GetAttrs() InodeAttrs {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.Attrs
}

// SetAttrs sets n's flags and project.
func (n *Inode) SetAttrs(a InodeAttrs) {
	n.mu.Lock()
	n.Attrs = a
	n.mu.Unlock()
}
