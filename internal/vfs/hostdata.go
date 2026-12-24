package vfs

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// idleClose is how long a host file stays open after a use that did not go
// through an open guest file (page faults of a mapping, truncate by path).
const idleClose = time.Second

// HostData is a host file. Like on Linux, the host file is open while a guest
// has it open (Open, Release), so that other Windows programs can use it
// afterwards. It is opened for writing only when the guest writes: a program
// that does not share write access cannot open a file that has a writer.
type HostData struct {
	mu       sync.RWMutex // held for reading while f is in use
	f        *os.File
	writable bool // f allows writing
	Path     string
	size     int64     // fallback while f is nil
	users    int       // open guest files
	unlinked bool      // Path no longer names this file
	private  bool      // in the container's writable layer; stays open
	dropped  bool      // private, and deleted with its last name (drop)
	fs       *FS       // of a private file, for FS.CloseFiles
	root     *hostRoot // of a file in a bind mount
	lock     *HostLock // made by Inode.HostLock

	mapped atomic.Bool // a mapping may read the file without a user
	used   atomic.Bool // used since the idle timer last looked
	dirty  atomic.Bool // written since the last Sync
	fixed  atomic.Bool // writing through f does not change the time, see setTimes

	touched atomic.Int64 // file time after the last change by a guest (Unix ns)

	// The size of a private file, which only this process changes, is
	// kept once known: programs ask for it often (PostgreSQL seeks to the
	// end of a table to count its blocks). Writes, which run together
	// under h.mu read-locked, only make it larger; what else changes it
	// holds h.mu.
	sizeKnown atomic.Bool
	sizeMax   atomic.Int64 // at least the end of each write since !sizeKnown
}

// grown notes that the file is at least end bytes long.
func (h *HostData) grown(end int64) {
	for {
		old := h.sizeMax.Load()
		if end <= old || h.sizeMax.CompareAndSwap(old, end) {
			return
		}
	}
}

// exclusive runs fn on the file opened for writing, with h.mu held. What
// it does to the size is found again afterwards.
func (h *HostData) exclusive(fn func(f *os.File) error) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.open(true); err != nil {
		return err
	}
	f := h.f
	h.writing(f)
	defer h.touch(f)
	h.sizeKnown.Store(false)
	h.sizeMax.Store(0)
	return fn(f)
}

// newHostData wraps a file that was just created.
func newHostData(f *os.File, path string) *HostData {
	h := &HostData{f: f, Path: path, writable: true}
	h.dirty.Store(true) // the new directory entry
	h.touch(f)
	h.closeWhenIdle()
	return h
}

// touch notes that a guest changed the file f until now.
func (h *HostData) touch(f *os.File) {
	if h.private {
		return // nobody else does
	}
	for now := changeTime(f); ; {
		old := h.touched.Load()
		if now <= old || h.touched.CompareAndSwap(old, now) {
			return
		}
	}
}

// Open registers a guest file using h. Release must be called for it.
func (h *HostData) Open(write bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.open(write); err != nil {
		return err
	}
	h.users++
	return nil
}

// Release undoes one Open and closes the host file after the last one.
func (h *HostData) Release() {
	h.mu.Lock()
	h.users--
	orphan := h.users == 0 && h.private && h.unlinked && !h.mapped.Load()
	if h.users == 0 && !orphan && !h.pinned() {
		h.close()
	}
	h.mu.Unlock()
	if orphan {
		h.drop()
	}
}

// orphan notes that a file of the writable layer has no name any more, and
// deletes it if nothing uses it either. A file that was ever mapped stays:
// mappings are not counted, a private one may still read it.
func (h *HostData) orphan() {
	h.mu.Lock()
	h.unlinked = true
	free := h.users == 0 && !h.mapped.Load()
	h.mu.Unlock()
	if free {
		h.drop()
	}
}

// drop deletes a file of the writable layer and forgets it.
func (h *HostData) drop() {
	h.mu.Lock()
	h.dropped = true
	h.mu.Unlock()
	h.remove()
	if fs := h.fs; fs != nil {
		fs.mu.Lock()
		delete(fs.open, h)
		fs.mu.Unlock()
	}
}

// pinned reports whether f must stay open without users: it is the only way
// left to reach the contents of an unlinked file. The garbage collector
// closes it together with the last mapping.
func (h *HostData) pinned() bool { return h.private || h.unlinked && h.mapped.Load() }

// closeWhenIdle closes f once it was not used for idleClose.
func (h *HostData) closeWhenIdle() {
	if h.private {
		return
	}
	h.used.Store(false)
	var timer *time.Timer
	var mu sync.Mutex // orders the assignment of timer before its use
	mu.Lock()
	defer mu.Unlock()
	timer = time.AfterFunc(idleClose, func() {
		mu.Lock()
		defer mu.Unlock()
		h.mu.Lock()
		defer h.mu.Unlock()
		switch {
		case h.f == nil || h.users > 0 || h.pinned():
		case h.used.Swap(false):
			timer.Reset(idleClose)
		default:
			h.close()
		}
	})
}

// open opens the file unless it is open with the needed access. The caller
// holds h.mu.
func (h *HostData) open(write bool) error {
	if h.f != nil && (h.writable || !write) {
		return nil
	}
	if h.unlinked {
		if h.f != nil {
			return EACCES
		}
		return EIO
	}
	flag := os.O_RDONLY
	if write {
		flag = os.O_RDWR
	}
	f, err := h.root.open(h.Path, flag)
	if err != nil {
		return hostErr(err)
	}
	if h.f != nil {
		h.f.Close()
	}
	h.f, h.writable = f, write
	h.fixed.Store(false)
	if h.fs != nil {
		h.fs.track(h)
	}
	return nil
}

// close closes the host file. The caller holds h.mu.
func (h *HostData) close() {
	if h.f == nil {
		return
	}
	if fi, err := h.f.Stat(); err == nil {
		h.size = fi.Size()
	}
	h.f.Close()
	h.f, h.writable = nil, false
}

// Close closes the host file; the next use opens it again.
func (h *HostData) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.close()
}

// remove deletes the host file and closes it.
func (h *HostData) remove() {
	h.mu.Lock()
	defer h.mu.Unlock()
	os.Remove(h.Path)
	h.unlinked = true
	h.close()
}

// acquire returns the open file with h.mu read-locked.
func (h *HostData) acquire(write bool) (*os.File, error) {
	for {
		h.mu.RLock()
		if h.f != nil && (h.writable || !write) {
			h.used.Store(true)
			return h.f, nil
		}
		h.mu.RUnlock()
		h.mu.Lock()
		err := h.open(write)
		if err == nil && h.users == 0 {
			h.closeWhenIdle()
		}
		h.mu.Unlock()
		if err != nil {
			return nil, err
		}
	}
}

func (h *HostData) ReadAt(p []byte, off int64) (int, error) {
	f, err := h.acquire(false)
	if err != nil {
		return 0, err
	}
	defer h.mu.RUnlock()
	return f.ReadAt(p, off)
}

// writing is called before f changes.
func (h *HostData) writing(f *os.File) {
	h.dirty.Store(true)
	if h.fixed.Load() && h.fixed.Swap(false) {
		resumeFileTimes(f)
	}
}

func (h *HostData) WriteAt(p []byte, off int64) (int, error) {
	f, err := h.acquire(true)
	if err != nil {
		return 0, err
	}
	defer h.mu.RUnlock()
	h.writing(f)
	defer h.touch(f)
	n, err := f.WriteAt(p, off)
	if n > 0 && h.private {
		h.grown(off + int64(n))
	}
	return n, err
}

func (h *HostData) Truncate(size int64) error {
	if h.private {
		return h.exclusive(func(f *os.File) error {
			if err := f.Truncate(size); err != nil {
				return hostErr(err)
			}
			h.sizeMax.Store(size)
			h.sizeKnown.Store(true)
			return nil
		})
	}
	f, err := h.acquire(true)
	if err != nil {
		return err
	}
	defer h.mu.RUnlock()
	h.writing(f)
	defer h.touch(f)
	if err := f.Truncate(size); err != nil {
		return hostErr(err) // EFBIG, ENOSPC
	}
	return nil
}

// Zero makes a range within the file zeros and gives its space back. If the
// host cannot do that, it fails and the file is as it was.
func (h *HostData) Zero(off, n int64) error {
	if h.private {
		return h.exclusive(func(f *os.File) error { return punchHost(f, off, n) })
	}
	f, err := h.acquire(true)
	if err != nil {
		return err
	}
	defer h.mu.RUnlock()
	h.writing(f)
	defer h.touch(f)
	return punchHost(f, off, n)
}

func (h *HostData) Size() int64 {
	if h.private && h.sizeKnown.Load() {
		return h.sizeMax.Load()
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	var fi os.FileInfo
	var err error
	if h.f != nil {
		fi, err = h.f.Stat()
	} else if !h.unlinked {
		fi, err = h.root.lstat(h.Path) // it may have changed on the host
	}
	if fi == nil || err != nil {
		return h.size
	}
	if h.private && h.f != nil {
		// Writes that ended after the stat are in sizeMax.
		h.grown(fi.Size())
		h.sizeKnown.Store(true)
		return h.sizeMax.Load()
	}
	return fi.Size()
}

// Sync writes the file to disk. The container's writable layer is skipped:
// while the container runs, its directory tree exists only in this process, so
// changes cannot outlive a crash anyway.
func (h *HostData) Sync() error {
	if h.private || !h.dirty.Swap(false) {
		return nil
	}
	f, err := h.acquire(true)
	if err == nil {
		defer h.mu.RUnlock()
		if err = syncHostFile(f); err == nil {
			return nil
		}
	}
	h.dirty.Store(true)
	return EIO
}

// StartWriteback starts writing a range of the file to disk without waiting
// for it, as a hint (sync_file_range with SYNC_FILE_RANGE_WRITE). The file
// stays dirty: only Sync makes it durable. Like Sync, it skips the writable
// layer, and files that were not written since the last Sync.
func (h *HostData) StartWriteback(off, n int64) {
	if h.private || !h.dirty.Load() {
		return
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.f != nil {
		writebackHost(h.f, off, n)
	}
}

// detach prepares h for the removal of its name.
func (h *HostData) detach() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.f == nil && h.mapped.Load() {
		h.open(false)
	}
	h.unlinked = true
	if h.users == 0 && !h.pinned() {
		h.close()
	}
}

func (h *HostData) attach() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.dropped {
		return // there is no file to attach
	}
	h.unlinked = false
	if h.f != nil && h.users == 0 {
		h.closeWhenIdle()
	}
}

// detach is called before the name of n is removed from the host; the
// returned function undoes it.
func (n *Inode) detach() func() {
	h, ok := n.Data.(*HostData)
	if !ok {
		return func() {}
	}
	h.detach()
	return h.attach
}

// HardLink gives the file c another name in the directory n (link(2)). It
// fails with EEXIST if the name exists, which is decided with n locked.
func (n *Inode) HardLink(name string, c *Inode) error {
	if n.Host != "" {
		return n.LinkHost(name, c)
	}
	defer lockHost(n)()
	if n.gone {
		return ENOENT
	}
	if n.Child(name) != nil {
		return EEXIST
	}
	c.mu.Lock()
	c.Nlink++
	c.Ctime = time.Now()
	d := c.Data
	c.mu.Unlock()
	if h, ok := d.(*HostData); ok && h.private {
		h.attach() // a file of O_TMPFILE, say, that had no name
	}
	n.SetChild(name, c)
	return nil
}

// LinkHost makes a hard link to the file c as name in the host directory n.
// The new name gets its own inode, because each one tracks a single host
// path.
func (n *Inode) LinkHost(name string, c *Inode) error {
	defer lockHost(n)()
	if n.Child(name) != nil {
		return EEXIST
	}
	if c.Host == "" {
		if c.IsReg() && c.Nlink == 0 {
			if err := n.settle(name, c); err != nil {
				return err
			}
		}
		c.Nlink++
		n.SetChild(name, c)
		return nil
	}
	if c.gone {
		return ENOENT
	}
	p := filepath.Join(n.Host, hostName(name))
	if err := n.FS.host.link(c.Host, p); err != nil {
		return hostErr(err)
	}
	e, err := n.FS.host.stat(p)
	if err != nil {
		return EIO
	}
	l := n.FS.node(e)
	l.Mode, l.UID, l.GID = c.Mode, c.UID, c.GID
	n.SetChild(name, l)
	return nil
}

// Open registers an open guest file; call the returned function when it is
// closed.
func (n *Inode) Open(write bool) (release func(), err error) {
	h, ok := n.Contents().(*HostData)
	if !ok {
		return func() {}, nil
	}
	if err := h.Open(write); err != nil {
		return nil, err
	}
	return h.Release, nil
}

// SetMapped notes that a mapping of n can outlive its open files.
func (n *Inode) SetMapped() {
	if h, ok := n.Contents().(*HostData); ok {
		h.mapped.Store(true)
	}
}

// Sync writes a file or directory to disk if it lives on the host.
func (n *Inode) Sync() error {
	if h, ok := n.Contents().(*HostData); ok {
		return h.Sync()
	}
	if n.IsDir() && n.Host != "" && !n.dirSynced.Swap(true) {
		// Makes created, removed and renamed entries durable. Not every file
		// system supports it. Only once until bacon changes it again
		// (PostgreSQL syncs its directories after each file it makes
		// durable).
		syncHostDir(n.Host)
	}
	return nil
}

// StartWriteback starts writing a range of a host file to disk, as a hint.
func (n *Inode) StartWriteback(off, length int64) {
	if h, ok := n.Contents().(*HostData); ok {
		h.StartWriteback(off, length)
	}
}

// SyncAll writes all changed host files below n to disk, including mounts.
func (n *Inode) SyncAll() error {
	var first error
	n = cross(n)
	if n.GenDir != nil || n.Gen != nil {
		return nil
	}
	if err := n.Sync(); err != nil {
		first = err
	}
	n.mu.Lock()
	children := make([]*Inode, 0, len(n.children))
	for _, c := range n.children {
		children = append(children, c)
	}
	n.mu.Unlock()
	for _, c := range children {
		if err := c.SyncAll(); err != nil && first == nil {
			first = err
		}
	}
	return first
}
