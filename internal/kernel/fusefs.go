package kernel

// The file systems of FUSE daemons (fuse.go): a vfs.Remote whose inodes
// stand for the daemon's nodes. A directory's entries in the tree are those
// looked up, each valid for as long as the daemon said (entry_valid), and
// the attributes of an inode as well (attr_valid); after that, or when the
// daemon invalidates them, they are asked for again. An inode that nothing
// holds any more (no entry, open file, mount or mapping) is garbage, and the
// daemon gets a FORGET for the lookups that it answered with it.
//
// The system calls ask the daemon for everything else themselves, with the
// caller's credentials (the fuse* methods of Thread). Without the mount
// option default_permissions, as Android mounts it, the daemon decides who
// may do what: the kernel checks no permission bits.

import (
	"encoding/binary"
	"io"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vfs"
)

// fuseNode is the state of an inode of a FUSE file system.
type fuseNode struct {
	c   *fuseConn
	id  uint64 // the daemon's node ID
	gen uint64
	// lookups counts the daemon's answers with this inode, which a FORGET
	// gives back; nil for the root.
	lookups *fuseLookups

	mu        sync.Mutex
	ino       uint64 // as the daemon says
	size      int64
	blocks    uint64
	blksize   uint32
	attrUntil time.Time // attributes are valid until then
	// Of a directory, until when each entry in the tree is valid, and the
	// names the daemon said are not there (negative entries).
	dents, neg map[string]time.Time
	// Open handles, which reads and writes of mappings borrow (fuseData).
	handles map[*fuseHandle]struct{}
}

type fuseLookups struct {
	c  *fuseConn
	id uint64
	n  atomic.Uint64
}

// fuseNodes finds the inodes by node ID, for notifications and lookups that
// find an inode again. They are held weakly: garbage is forgotten.
type fuseNodes struct {
	mu sync.Mutex
	m  map[uint64]weak.Pointer[vfs.Inode]
}

func fuseNodeOf(n *vfs.Inode) *fuseNode {
	if n == nil {
		return nil
	}
	fn, _ := n.Remote.(*fuseNode)
	return fn
}

func (fn *fuseNode) Size() int64 {
	fn.mu.Lock()
	defer fn.mu.Unlock()
	return fn.size
}

// grow makes the file at least end long, after a write.
func (fn *fuseNode) grow(end int64) {
	fn.mu.Lock()
	fn.size = max(fn.size, end)
	fn.mu.Unlock()
}

// stale makes the attributes be asked for again: they changed.
func (fn *fuseNode) stale() {
	fn.mu.Lock()
	fn.attrUntil = time.Time{}
	fn.mu.Unlock()
}

func (c *fuseConn) inode(id uint64) *vfs.Inode {
	if id == fuseRootID {
		return c.root
	}
	c.nodes.mu.Lock()
	defer c.nodes.mu.Unlock()
	return c.nodes.m[id].Value()
}

// fuseAttr is struct fuse_attr.
type fuseAttr struct {
	ino, size, blocks                uint64
	atime, mtime, ctime              uint64
	atimensec, mtimensec, ctimensec  uint32
	mode, nlink, uid, gid, rdev, bsz uint32
}

const fuseAttrSize = 88

func parseFuseAttr(b []byte) fuseAttr {
	le := binary.LittleEndian
	return fuseAttr{
		ino: le.Uint64(b), size: le.Uint64(b[8:]), blocks: le.Uint64(b[16:]),
		atime: le.Uint64(b[24:]), mtime: le.Uint64(b[32:]), ctime: le.Uint64(b[40:]),
		atimensec: le.Uint32(b[48:]), mtimensec: le.Uint32(b[52:]), ctimensec: le.Uint32(b[56:]),
		mode: le.Uint32(b[60:]), nlink: le.Uint32(b[64:]), uid: le.Uint32(b[68:]), gid: le.Uint32(b[72:]),
		rdev: le.Uint32(b[76:]), bsz: le.Uint32(b[80:]),
	}
}

// setAttr takes what the daemon says of n.
func (fn *fuseNode) setAttr(n *vfs.Inode, a fuseAttr, until time.Time) {
	fn.mu.Lock()
	defer fn.mu.Unlock()
	fn.ino, fn.size, fn.blocks, fn.blksize = a.ino, int64(a.size), a.blocks, a.bsz
	fn.attrUntil = until
	n.Mode = n.Mode&S_IFMT | a.mode&0o7777
	n.UID, n.GID, n.Nlink, n.Rdev = a.uid, a.gid, a.nlink, uint64(a.rdev)
	n.Atime = time.Unix(int64(a.atime), int64(a.atimensec))
	n.Mtime = time.Unix(int64(a.mtime), int64(a.mtimensec))
	n.Ctime = time.Unix(int64(a.ctime), int64(a.ctimensec))
}

func (fn *fuseNode) valid() bool {
	fn.mu.Lock()
	defer fn.mu.Unlock()
	return time.Now().Before(fn.attrUntil)
}

func fuseTypeOK(mode uint32) bool {
	switch mode & S_IFMT {
	case S_IFREG, S_IFDIR, S_IFLNK, S_IFCHR, S_IFBLK, S_IFIFO, S_IFSOCK:
		return true
	}
	return false
}

// fuseEntrySize is that of struct fuse_entry_out.
const fuseEntrySize = 40 + fuseAttrSize

// entry takes a struct fuse_entry_out: the inode it names, nil for a
// negative entry, and until when the entry is valid.
func (c *fuseConn) entry(b []byte) (*vfs.Inode, time.Time, error) {
	if len(b) < fuseEntrySize {
		return nil, time.Time{}, EIO
	}
	le := binary.LittleEndian
	id, gen := le.Uint64(b), le.Uint64(b[8:])
	until := fuseUntil(le.Uint64(b[16:]), le.Uint32(b[32:]))
	attrUntil := fuseUntil(le.Uint64(b[24:]), le.Uint32(b[36:]))
	if id == 0 {
		return nil, until, nil
	}
	a := parseFuseAttr(b[40:])
	if !fuseTypeOK(a.mode) {
		return nil, time.Time{}, EIO
	}
	if id == fuseRootID {
		if a.mode&S_IFMT != S_IFDIR {
			return nil, time.Time{}, EIO
		}
		fuseNodeOf(c.root).setAttr(c.root, a, attrUntil)
		return c.root, until, nil
	}
	c.nodes.mu.Lock()
	n := c.nodes.m[id].Value()
	if n != nil {
		if fn := fuseNodeOf(n); n.Mode&S_IFMT != a.mode&S_IFMT || fn.gen != gen {
			n = nil // another file of the same ID
		}
	}
	if n == nil {
		n = c.newInode(id, gen, a.mode)
		c.nodes.m[id] = weak.Make(n)
	}
	fn := fuseNodeOf(n)
	fn.lookups.n.Add(1)
	c.nodes.mu.Unlock()
	fn.setAttr(n, a, attrUntil)
	return n, until, nil
}

// newInode makes the inode of a node, which the daemon is told to forget
// when it is garbage.
func (c *fuseConn) newInode(id, gen uint64, mode uint32) *vfs.Inode {
	n := vfs.NewInode(c.fs, mode&S_IFMT)
	fn := &fuseNode{c: c, id: id, gen: gen, lookups: &fuseLookups{c: c, id: id}}
	n.Remote = fn
	switch {
	case n.IsReg():
		n.Data = &fuseData{n: fn}
	case n.IsDir():
		fn.dents, fn.neg = map[string]time.Time{}, map[string]time.Time{}
	case n.IsSymlink():
		// For what reads the target without a caller (vfs.Inode.Link).
		n.GenLink = func() string {
			s, _ := c.readlink(nil, fn)
			return s
		}
	}
	runtime.AddCleanup(n, (*fuseLookups).forget, fn.lookups)
	return n
}

// forget tells the daemon that the kernel no longer has the inode.
func (l *fuseLookups) forget() {
	c := l.c
	c.nodes.mu.Lock()
	if p, ok := c.nodes.m[l.id]; ok && p.Value() == nil {
		delete(c.nodes.m, l.id)
	}
	c.nodes.mu.Unlock()
	if n := l.n.Load(); n > 0 {
		c.send(nil, fuseForget, l.id, fuseBuf(nil).u64(n), false)
	}
}

// Lookup implements vfs.Remote.
func (c *fuseConn) Lookup(cl vfs.Caller, dir *vfs.Inode, name string) (*vfs.Inode, error) {
	t, _ := cl.(*Thread)
	dn := fuseNodeOf(dir)
	if dn == nil {
		return nil, ENOENT
	}
	now := time.Now()
	dn.mu.Lock()
	if until, ok := dn.dents[name]; ok && now.Before(until) {
		dn.mu.Unlock()
		if n := dir.Cached(name); n != nil {
			return n, nil
		}
	} else if until, ok := dn.neg[name]; ok && now.Before(until) {
		dn.mu.Unlock()
		return nil, ENOENT
	} else {
		dn.mu.Unlock()
	}
	if len(name) > 255 {
		return nil, ENAMETOOLONG
	}
	out, err := c.call(t, fuseLookup, dn.id, fuseBuf(nil).str(name))
	if err == ENOENT {
		c.dropEntry(dir, dn, name)
		return nil, ENOENT
	}
	if err != nil {
		return nil, err
	}
	n, until, err := c.entry(out)
	if err != nil {
		return nil, err
	}
	if n == nil {
		c.dropEntry(dir, dn, name)
		dn.mu.Lock()
		dn.neg[name] = until
		dn.mu.Unlock()
		return nil, ENOENT
	}
	c.setEntry(dir, dn, name, n, until)
	return n, nil
}

// setEntry puts n at name in dir, valid until then.
func (c *fuseConn) setEntry(dir *vfs.Inode, dn *fuseNode, name string, n *vfs.Inode, until time.Time) {
	if n == c.root {
		return // the root of the mount is not an entry of its own (".." of EXPORT_SUPPORT)
	}
	if dir.Cached(name) != n {
		dir.CacheChild(name, n)
	}
	dn.mu.Lock()
	dn.dents[name] = until
	delete(dn.neg, name)
	dn.mu.Unlock()
}

// dropEntry forgets the entry name of dir.
func (c *fuseConn) dropEntry(dir *vfs.Inode, dn *fuseNode, name string) *vfs.Inode {
	dn.mu.Lock()
	delete(dn.dents, name)
	delete(dn.neg, name)
	dn.mu.Unlock()
	return dir.UncacheChild(name)
}

// Readlink implements vfs.Remote.
func (c *fuseConn) Readlink(cl vfs.Caller, n *vfs.Inode) (string, error) {
	t, _ := cl.(*Thread)
	fn := fuseNodeOf(n)
	if fn == nil {
		return "", EINVAL
	}
	return c.readlink(t, fn)
}

func (c *fuseConn) readlink(t *Thread, fn *fuseNode) (string, error) {
	out, err := c.call(t, fuseReadlink, fn.id, nil)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// getattr asks for the attributes of n, unless those it has are valid or
// force is set.
func (c *fuseConn) getattr(t *Thread, n *vfs.Inode, force bool) error {
	fn := fuseNodeOf(n)
	if fn == nil || !force && fn.valid() {
		return nil
	}
	out, err := c.call(t, fuseGetattr, fn.id, fuseBuf(nil).u32(0).u32(0).u64(0))
	if err != nil {
		return err
	}
	return fn.attrOut(n, out)
}

// attrOut takes a struct fuse_attr_out.
func (fn *fuseNode) attrOut(n *vfs.Inode, out []byte) error {
	if len(out) < 16+fuseAttrSize {
		return EIO
	}
	a := parseFuseAttr(out[16:])
	if a.mode&S_IFMT != n.Mode&S_IFMT {
		return EIO // it is another file now; Linux makes it a bad inode
	}
	le := binary.LittleEndian
	fn.setAttr(n, a, fuseUntil(le.Uint64(out), le.Uint32(out[8:])))
	return nil
}

func (c *fuseConn) invalInode(id uint64) error {
	n := c.inode(id)
	if n == nil {
		return ENOENT
	}
	fuseNodeOf(n).stale()
	return nil
}

// invalEntry forgets the entry name of the directory parent (if child is
// not 0, only if it is that node), as the daemon says.
func (c *fuseConn) invalEntry(parent uint64, name string, child uint64) error {
	dir := c.inode(parent)
	if dir == nil || !dir.IsDir() {
		return ENOENT
	}
	dn := fuseNodeOf(dir)
	if child != 0 {
		if n := dir.Cached(name); n == nil || fuseNodeOf(n).id != child {
			return ENOENT
		}
	}
	if n := c.dropEntry(dir, dn, name); n != nil {
		fuseNodeOf(n).stale()
	}
	dn.stale()
	return nil
}

// fuseHandle is a file handle of the daemon (OPEN, OPENDIR, CREATE).
type fuseHandle struct {
	c     *fuseConn
	fn    *fuseNode
	fh    uint64
	flags uint32 // of open
	dir   bool
	// none is set for a daemon without OPEN (FUSE_NO_OPEN_SUPPORT): there
	// is nothing to release.
	none bool
	refs atomic.Int32 // the file, and what borrows it
}

// put drops a reference; the last releases the handle.
func (h *fuseHandle) put() {
	if h.refs.Add(-1) != 0 || h.none {
		return
	}
	op := uint32(fuseRelease)
	if h.dir {
		op = fuseReleasedir
	}
	h.c.cast(op, h.fn.id, fuseBuf(nil).u64(h.fh).u32(h.flags).u32(0).u64(0))
}

// fuseOpenFlags are the flags of open that the daemon is given.
func fuseOpenFlags(flags int) uint32 {
	return uint32(flags &^ (O_CREAT | O_EXCL | O_NOCTTY | O_CLOEXEC))
}

// open asks for a handle of fn (op OPEN or OPENDIR).
func (c *fuseConn) open(t *Thread, fn *fuseNode, op uint32, flags uint32) (*fuseHandle, error) {
	h := &fuseHandle{c: c, fn: fn, flags: flags, dir: op == fuseOpendir}
	h.refs.Store(1)
	out, err := c.call(t, op, fn.id, fuseBuf(nil).u32(flags).u32(0))
	noOpen := uint32(fuseNoOpenSupport)
	if h.dir {
		noOpen = fuseNoOpendirSupport
	}
	switch {
	case err == ENOSYS && c.flags&noOpen != 0:
		h.none = true
		return h, nil
	case err != nil:
		return nil, err
	case len(out) < 16:
		return nil, EIO
	}
	h.fh = binary.LittleEndian.Uint64(out)
	return h, nil
}

func (fn *fuseNode) addHandle(h *fuseHandle) {
	fn.mu.Lock()
	if fn.handles == nil {
		fn.handles = map[*fuseHandle]struct{}{}
	}
	fn.handles[h] = struct{}{}
	fn.mu.Unlock()
}

// borrow returns an open handle of fn to read (or write) with, held for the
// caller; nil if there is none.
func (fn *fuseNode) borrow(write bool) *fuseHandle {
	fn.mu.Lock()
	defer fn.mu.Unlock()
	for h := range fn.handles {
		acc := int(h.flags) & O_ACCMODE
		if write && acc != O_RDONLY || !write && acc != O_WRONLY {
			h.refs.Add(1)
			return h
		}
	}
	return nil
}

// ioSize is how much one READ asks for.
func (c *fuseConn) ioSize() int {
	n := int(c.maxPages) * 4096
	if c.maxReadOpt > 0 {
		n = min(n, int(c.maxReadOpt))
	}
	return max(n, 4096)
}

// read reads p at off with h.
func (c *fuseConn) read(t *Thread, h *fuseHandle, p []byte, off int64) (int, error) {
	total := 0
	for total < len(p) {
		size := min(len(p)-total, c.ioSize())
		var in fuseBuf
		in = in.u64(h.fh).u64(uint64(off) + uint64(total)).u32(uint32(size)).u32(0).u64(0).u32(h.flags).u32(0)
		out, err := c.call(t, fuseRead, h.fn.id, in)
		if err != nil {
			if total > 0 {
				return total, nil
			}
			return 0, err
		}
		n := copy(p[total:total+size], out)
		total += n
		if n < size {
			break // the end
		}
	}
	return total, nil
}

// write writes p at off with h.
func (c *fuseConn) write(t *Thread, h *fuseHandle, p []byte, off int64) (int, error) {
	total := 0
	for total < len(p) {
		size := min(len(p)-total, int(c.maxWrite))
		var in fuseBuf
		in = make(fuseBuf, 0, 40+size)
		in = in.u64(h.fh).u64(uint64(off) + uint64(total)).u32(uint32(size)).u32(0).u64(0).u32(h.flags).u32(0)
		in = append(in, p[total:total+size]...)
		out, err := c.call(t, fuseWrite, h.fn.id, in)
		if err == nil && len(out) < 8 {
			err = EIO
		}
		if err != nil {
			if total > 0 {
				return total, nil
			}
			return 0, err
		}
		n := int(binary.LittleEndian.Uint32(out))
		if n > size {
			return total, EIO
		}
		total += n
		if n < size {
			break
		}
	}
	return total, nil
}

// fuseData is the contents of a regular file for what reads and writes it
// without an open file of its own, as exec does. It borrows a handle of an
// open file, or opens one for the while. (Mappings do not read through it:
// see fuseSnapshot.)
type fuseData struct{ n *fuseNode }

func (d *fuseData) Size() int64 { return d.n.Size() }

func (d *fuseData) handle(write bool) (*fuseHandle, error) {
	if h := d.n.borrow(write); h != nil {
		return h, nil
	}
	flags := uint32(O_RDONLY)
	if write {
		flags = O_RDWR
	}
	return d.n.c.open(nil, d.n, fuseOpen, flags)
}

func (d *fuseData) ReadAt(p []byte, off int64) (int, error) {
	h, err := d.handle(false)
	if err != nil {
		return 0, err
	}
	defer h.put()
	n, err := d.n.c.read(nil, h, p, off)
	if err == nil && n < len(p) {
		err = io.EOF
	}
	return n, err
}

func (d *fuseData) WriteAt(p []byte, off int64) (int, error) {
	h, err := d.handle(true)
	if err != nil {
		return 0, err
	}
	defer h.put()
	n, err := d.n.c.write(nil, h, p, off)
	if n > 0 {
		d.n.grow(off + int64(n))
		d.n.stale()
	}
	return n, err
}

func (d *fuseData) Truncate(size int64) error {
	n := d.n.c.inode(d.n.id)
	if n == nil {
		return ENOENT
	}
	return d.n.c.setattr(nil, n, fuseSetattrArgs{valid: fattrSize, size: uint64(size)})
}

// Bits of fuse_setattr_in.valid.
const (
	fattrMode     = 1 << 0
	fattrUID      = 1 << 1
	fattrGID      = 1 << 2
	fattrSize     = 1 << 3
	fattrAtime    = 1 << 4
	fattrMtime    = 1 << 5
	fattrFh       = 1 << 6
	fattrAtimeNow = 1 << 7
	fattrMtimeNow = 1 << 8
)

type fuseSetattrArgs struct {
	valid        uint32
	fh, size     uint64
	atime, mtime time.Time
	mode         uint32
	uid, gid     uint32
}

func (c *fuseConn) setattr(t *Thread, n *vfs.Inode, a fuseSetattrArgs) error {
	fn := fuseNodeOf(n)
	var in fuseBuf
	in = in.u32(a.valid).u32(0).u64(a.fh).u64(a.size).u64(0)
	in = in.u64(uint64(a.atime.Unix())).u64(uint64(a.mtime.Unix())).u64(0)
	in = in.u32(uint32(a.atime.Nanosecond())).u32(uint32(a.mtime.Nanosecond())).u32(0)
	in = in.u32(a.mode).u32(0).u32(a.uid).u32(a.gid).u32(0)
	out, err := c.call(t, fuseSetattr, fn.id, in)
	if err != nil {
		return err
	}
	if err := fn.attrOut(n, out); err != nil {
		return err
	}
	if a.valid&fattrSize != 0 {
		c.k.fileTruncated(n, int64(a.size))
	}
	return nil
}

// fuseFile is an open regular file of a FUSE file system.
type fuseFile struct {
	fileBase
	h       *fuseHandle
	n       *vfs.Inode
	release func()
}

func (f *fuseFile) Read(t *Thread, file *File, p []byte) (int, error) {
	file.mu.Lock()
	defer file.mu.Unlock()
	n, err := f.Pread(t, file, p, file.Off)
	file.Off += int64(n)
	return n, err
}

func (f *fuseFile) Pread(t *Thread, file *File, p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, EINVAL
	}
	n, err := f.h.c.read(t, f.h, p, off)
	if n > 0 {
		t.P.k.fileEvent(f.n, file.at, IN_ACCESS)
	}
	return n, err
}

func (f *fuseFile) Write(t *Thread, file *File, p []byte) (int, error) {
	file.mu.Lock()
	defer file.mu.Unlock()
	if file.Flags()&O_APPEND != 0 {
		if err := f.h.c.getattr(t, f.n, false); err != nil {
			return 0, err
		}
		file.Off = f.n.Size()
	}
	n, err := f.Pwrite(t, file, p, file.Off)
	file.Off += int64(n)
	return n, err
}

func (f *fuseFile) Pwrite(t *Thread, file *File, p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, EINVAL
	}
	n, err := f.h.c.write(t, f.h, p, off)
	if n > 0 {
		fn := fuseNodeOf(f.n)
		fn.grow(off + int64(n))
		fn.stale()
		t.P.k.fileEvent(f.n, file.at, IN_MODIFY)
	}
	return n, err
}

func (f *fuseFile) Seek(file *File, off int64, whence int) (int64, error) {
	c := f.h.c
	switch whence {
	case 2:
		c.getattr(nil, f.n, false)
	case 3, 4: // SEEK_DATA, SEEK_HOLE
		var in fuseBuf
		in = in.u64(f.h.fh).u64(uint64(off)).u32(uint32(whence)).u32(0)
		if out, err := c.call(nil, fuseLseek, fuseNodeOf(f.n).id, in); err == nil && len(out) >= 8 {
			file.mu.Lock()
			defer file.mu.Unlock()
			file.Off = int64(binary.LittleEndian.Uint64(out))
			return file.Off, nil
		} else if err != ENOSYS && err != nil {
			return 0, err
		}
	}
	file.mu.Lock()
	defer file.mu.Unlock()
	return seekCommon(&file.Off, f.n.Size(), off, whence)
}

func (f *fuseFile) Stat(*File) (Stat, error) { return inodeStat(f.n), nil }

// Release flushes the file and releases its handle, without waiting for
// the daemon: the closing thread has none to lend its VP with, and Linux
// releases asynchronously too.
func (f *fuseFile) Release() {
	h := f.h
	fn := h.fn
	fn.mu.Lock()
	delete(fn.handles, h)
	fn.mu.Unlock()
	f.release()
	if h.none {
		return
	}
	go func() {
		c := h.c
		if !c.noOp(fuseFlush) {
			c.call(nil, fuseFlush, fn.id, fuseBuf(nil).u64(h.fh).u32(0).u32(0).u64(0))
		}
		h.put()
	}()
}

// fuseDir is an open directory of a FUSE file system.
type fuseDir struct {
	fileBase
	h *fuseHandle
	n *vfs.Inode
}

func (d *fuseDir) Read(*Thread, *File, []byte) (int, error)  { return 0, EISDIR }
func (d *fuseDir) Write(*Thread, *File, []byte) (int, error) { return 0, EISDIR }
func (d *fuseDir) Stat(*File) (Stat, error)                  { return inodeStat(d.n), nil }
func (d *fuseDir) Release()                                  { d.h.put() }

func (d *fuseDir) Seek(f *File, off int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if whence == 1 {
		off += f.Off
	} else if whence != 0 {
		return 0, EINVAL
	}
	if off < 0 {
		return 0, EINVAL
	}
	f.Off = off
	return off, nil
}

// getdents reads entries with READDIR from the offset of the file, which is
// the daemon's cookie of the last entry read.
func (t *Thread) fuseGetdents(f *File, d *fuseDir, buf, count uint64, legacy bool) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	h := d.h
	size := uint32(min(uint64(uint32(count)), 128<<10))
	var in fuseBuf
	in = in.u64(h.fh).u64(uint64(f.Off)).u32(size).u32(0).u64(0).u32(h.flags).u32(0)
	got, err := h.c.call(t, fuseReaddir, h.fn.id, in)
	if err != nil {
		return errno(err)
	}
	le := binary.LittleEndian
	var out []byte
	// A struct linux_dirent64 (or linux_dirent) is no larger than the
	// struct fuse_dirent it comes from: they fit into count.
	for b := got; len(b) >= 24; {
		ino, off, nl, typ := le.Uint64(b), le.Uint64(b[8:]), int(le.Uint32(b[16:])), byte(le.Uint32(b[20:]))
		rec := (24 + nl + 7) &^ 7
		if nl == 0 || nl > 255 || rec > len(b) {
			if out == nil {
				return errno(EIO)
			}
			break
		}
		name := b[24 : 24+nl]
		b = b[rec:]
		reclen := (19 + nl + 1 + 7) &^ 7
		if legacy {
			reclen = (18 + nl + 2 + 7) &^ 7
		}
		if len(out)+reclen > int(count) {
			break
		}
		out = append(out, make([]byte, reclen)...)
		r := out[len(out)-reclen:]
		le.PutUint64(r[0:], ino)
		le.PutUint64(r[8:], off)
		le.PutUint16(r[16:], uint16(reclen))
		if legacy {
			copy(r[18:], name)
			r[reclen-1] = typ
		} else {
			r[18] = typ
			copy(r[19:], name)
		}
		f.Off = int64(off)
	}
	if len(got) > 0 && len(out) == 0 {
		return errno(EINVAL) // count is too small for an entry
	}
	if err := t.P.MM.CopyOut(buf, out); err != nil {
		return errno(EFAULT)
	}
	return uint64(len(out))
}

// fuseOpen opens n, a regular file or a directory of a FUSE file system.
func (t *Thread) fuseOpen(n *vfs.Inode, flags int, p string) (*File, error) {
	fn := fuseNodeOf(n)
	c := fn.c
	if n.IsDir() {
		if flags&O_ACCMODE != O_RDONLY {
			return nil, EISDIR
		}
		h, err := c.open(t, fn, fuseOpendir, fuseOpenFlags(flags))
		if err != nil {
			return nil, err
		}
		return NewFile(&fuseDir{h: h, n: n}, n, flags, p), nil
	}
	write := flags&O_ACCMODE != O_RDONLY
	trunc := write && flags&O_TRUNC != 0
	if write {
		if err := n.GetWrite(); err != nil {
			return nil, err
		}
	}
	fail := func(err error) (*File, error) {
		if write {
			n.PutWrite()
		}
		return nil, err
	}
	of := fuseOpenFlags(flags)
	if trunc && !c.atomicOTrunc {
		of &^= O_TRUNC
		if err := c.setattr(t, n, fuseSetattrArgs{valid: fattrSize}); err != nil {
			return fail(err)
		}
	}
	h, err := c.open(t, fn, fuseOpen, of)
	if err != nil {
		return fail(err)
	}
	if trunc {
		fn.mu.Lock()
		fn.size = 0
		fn.attrUntil = time.Time{}
		fn.mu.Unlock()
		t.P.k.fileTruncated(n, 0)
	}
	return t.fuseFile(n, h, flags, p), nil
}

func (t *Thread) fuseFile(n *vfs.Inode, h *fuseHandle, flags int, p string) *File {
	write := flags&O_ACCMODE != O_RDONLY
	unopen := n.NoteOpen()
	h.fn.addHandle(h)
	return NewFile(&fuseFile{h: h, n: n, release: func() {
		unopen()
		if write {
			n.PutWrite()
		}
	}}, n, flags, p)
}

// fuseCreate makes and opens name in dir (open with O_CREAT).
func (t *Thread) fuseCreate(dir *vfs.Inode, name string, flags int, mode uint32, p string) (*File, error) {
	dn := fuseNodeOf(dir)
	c := dn.c
	var in fuseBuf
	in = in.u32(uint32(flags &^ (O_NOCTTY | O_CLOEXEC))).u32(mode).u32(t.P.FS.Umask).u32(0).str(name)
	out, err := c.call(t, fuseCreate, dn.id, in)
	if err == ENOSYS {
		// MKNOD and OPEN, as Linux does then.
		n, err := t.fuseMake(dir, name, fuseMknod, fuseBuf(nil).u32(mode).u32(0).u32(t.P.FS.Umask).u32(0).str(name))
		if err != nil {
			return nil, err
		}
		if n.IsDir() {
			return nil, EISDIR
		}
		if write := flags&O_ACCMODE != O_RDONLY; write {
			if err := n.GetWrite(); err != nil {
				return nil, err
			}
		}
		h, err := c.open(t, fuseNodeOf(n), fuseOpen, fuseOpenFlags(flags&^O_TRUNC))
		if err != nil {
			if flags&O_ACCMODE != O_RDONLY {
				n.PutWrite()
			}
			return nil, err
		}
		return t.fuseFile(n, h, flags, p), nil
	}
	if err != nil {
		return nil, err
	}
	if len(out) < fuseEntrySize+16 {
		return nil, EIO
	}
	n, until, err := c.entry(out)
	if err != nil {
		return nil, err
	}
	if n == nil || !n.IsReg() {
		return nil, EIO
	}
	c.setEntry(dir, dn, name, n, until)
	dn.stale()
	h := &fuseHandle{c: c, fn: fuseNodeOf(n), fh: binary.LittleEndian.Uint64(out[fuseEntrySize:]), flags: fuseOpenFlags(flags)}
	h.refs.Store(1)
	if flags&O_ACCMODE != O_RDONLY {
		if err := n.GetWrite(); err != nil {
			h.put()
			return nil, err
		}
	}
	return t.fuseFile(n, h, flags, p), nil
}

// fuseMake makes an entry of dir with op (MKNOD, MKDIR, SYMLINK, LINK),
// whose arguments are in.
func (t *Thread) fuseMake(dir *vfs.Inode, name string, op uint32, in []byte) (*vfs.Inode, error) {
	dn := fuseNodeOf(dir)
	c := dn.c
	out, err := c.call(t, op, dn.id, in)
	if err != nil {
		return nil, err
	}
	n, until, err := c.entry(out)
	if err != nil {
		return nil, err
	}
	if n == nil {
		return nil, EIO
	}
	c.setEntry(dir, dn, name, n, until)
	dn.stale()
	return n, nil
}

func (t *Thread) fuseMkdir(dir *vfs.Inode, name string, mode uint32) (*vfs.Inode, error) {
	return t.fuseMake(dir, name, fuseMkdir, fuseBuf(nil).u32(mode).u32(t.P.FS.Umask).str(name))
}

func (t *Thread) fuseMknod(dir *vfs.Inode, name string, mode uint32, dev uint64) (*vfs.Inode, error) {
	return t.fuseMake(dir, name, fuseMknod, fuseBuf(nil).u32(mode).u32(uint32(dev)).u32(t.P.FS.Umask).u32(0).str(name))
}

func (t *Thread) fuseSymlink(dir *vfs.Inode, name, target string) (*vfs.Inode, error) {
	return t.fuseMake(dir, name, fuseSymlink, fuseBuf(nil).str(name).str(target))
}

func (t *Thread) fuseLink(dir *vfs.Inode, name string, src *vfs.Inode) error {
	n, err := t.fuseMake(dir, name, fuseLink, fuseBuf(nil).u64(fuseNodeOf(src).id).str(name))
	if err == nil && n != src {
		fuseNodeOf(src).stale()
	}
	return err
}

// fuseRemove removes name from dir (UNLINK or RMDIR).
func (t *Thread) fuseRemove(dir *vfs.Inode, name string, op uint32) error {
	dn := fuseNodeOf(dir)
	c := dn.c
	if _, err := c.call(t, op, dn.id, fuseBuf(nil).str(name)); err != nil {
		return err
	}
	if n := c.dropEntry(dir, dn, name); n != nil {
		fuseNodeOf(n).stale()
	}
	dn.stale()
	return nil
}

// fuseRename is rename with flags (RENAME_NOREPLACE, RENAME_EXCHANGE).
func (t *Thread) fuseRename(sdir *vfs.Inode, sname string, ddir *vfs.Inode, dname string, flags int) error {
	sn, dn := fuseNodeOf(sdir), fuseNodeOf(ddir)
	if dn == nil || dn.c != sn.c {
		return EXDEV
	}
	c := sn.c
	if src := sdir.Cached(sname); src != nil && src.IsDir() {
		// Not into itself, as Linux's VFS checks.
		for p := ddir; p != nil && p.FS == sdir.FS; p = p.Parent {
			if p == src {
				return EINVAL
			}
			if p == p.Parent {
				break
			}
		}
	}
	var err error
	if flags == 0 {
		_, err = c.call(t, fuseRename, sn.id, fuseBuf(nil).u64(dn.id).str(sname).str(dname))
	} else {
		_, err = c.call(t, fuseRename2, sn.id, fuseBuf(nil).u64(dn.id).u32(uint32(flags)).u32(0).str(sname).str(dname))
		if err == ENOSYS {
			err = EINVAL
		}
	}
	if err != nil {
		return err
	}
	const renameExchange = 2
	a, b := c.dropEntry(sdir, sn, sname), c.dropEntry(ddir, dn, dname)
	for _, n := range []*vfs.Inode{a, b} {
		if n != nil {
			fuseNodeOf(n).stale()
		}
	}
	// What was moved is where it went, to be looked up again.
	if a != nil {
		c.setEntry(ddir, dn, dname, a, time.Time{})
	}
	if b != nil && flags&renameExchange != 0 {
		c.setEntry(sdir, sn, sname, b, time.Time{})
	}
	sn.stale()
	dn.stale()
	return nil
}

// fuseSetattr changes attributes of n, with the checks of Linux if the
// mount has default_permissions.
func (t *Thread) fuseSetattr(n *vfs.Inode, a fuseSetattrArgs) uint64 {
	c := fuseNodeOf(n).c
	if err := c.setattr(t, n, a); err != nil {
		return errno(err)
	}
	if a.valid&fattrSize != 0 {
		t.P.k.fileEvent(n, t.at, IN_MODIFY)
	} else {
		t.P.k.fileEvent(n, t.at, IN_ATTRIB)
	}
	return 0
}

// fuseChecks reports whether the kernel checks permissions on n: with
// default_permissions, after asking for its attributes if they are stale.
func (t *Thread) fuseChecks(n *vfs.Inode) (bool, error) {
	fn := fuseNodeOf(n)
	if !fn.c.defaultPerms {
		return false, nil
	}
	return true, fn.c.getattr(t, n, false)
}

func (t *Thread) fuseChmod(n *vfs.Inode, mode uint32) uint64 {
	if check, err := t.fuseChecks(n); err != nil {
		return errno(err)
	} else if check {
		if !t.P.Creds.owns(n) {
			return errno(EPERM)
		}
		if !t.P.Creds.inGroup(n.GID) && !t.capable(capFSetID) {
			mode &^= S_ISGID
		}
	}
	return t.fuseSetattr(n, fuseSetattrArgs{valid: fattrMode, mode: n.Mode&S_IFMT | mode&0o7777})
}

func (t *Thread) fuseChown(n *vfs.Inode, uid, gid uint32) uint64 {
	if check, err := t.fuseChecks(n); err != nil {
		return errno(err)
	} else if check && !t.P.Creds.mayChown(n, uid, gid) {
		return errno(EPERM)
	}
	a := fuseSetattrArgs{uid: uid, gid: gid}
	if uid != noID {
		a.valid |= fattrUID
	}
	if gid != noID {
		a.valid |= fattrGID
	}
	if a.valid == 0 {
		return 0
	}
	return t.fuseSetattr(n, a)
}

func (t *Thread) fuseTruncate(n *vfs.Inode, size int64, fh *fuseHandle) uint64 {
	if size < 0 {
		return errno(EINVAL)
	}
	a := fuseSetattrArgs{valid: fattrSize, size: uint64(size)}
	if fh != nil && !fh.none {
		a.valid |= fattrFh
		a.fh = fh.fh
	}
	return t.fuseSetattr(n, a)
}

// fuseAccess is access(2) on a file system without default_permissions:
// ACCESS, which a daemon that does not have it allows.
func (t *Thread) fuseAccess(n *vfs.Inode, mode int) uint64 {
	c := fuseNodeOf(n).c
	_, err := c.call(t, fuseAccess, fuseNodeOf(n).id, fuseBuf(nil).u32(uint32(mode)).u32(0))
	if err == ENOSYS {
		return 0
	}
	return errno(err)
}

// fuseRevalidate asks for the attributes of n if it is of a FUSE file
// system and those it has are stale.
func (t *Thread) fuseRevalidate(n *vfs.Inode) error {
	if fn := fuseNodeOf(n); fn != nil {
		return fn.c.getattr(t, n, false)
	}
	return nil
}

// fuseFsync is fsync on an open file of a FUSE file system.
func (t *Thread) fuseFsync(f *File) (bool, error) {
	var h *fuseHandle
	op := uint32(fuseFsync)
	switch o := f.Ops.(type) {
	case *fuseFile:
		h = o.h
	case *fuseDir:
		h, op = o.h, fuseFsyncdir
	default:
		return false, nil
	}
	_, err := h.c.call(t, op, h.fn.id, fuseBuf(nil).u64(h.fh).u32(0).u32(0))
	if err == ENOSYS {
		err = nil
	}
	return true, err
}

func (t *Thread) fuseFallocate(file *File, f *fuseFile, mode int, off, n int64) uint64 {
	h := f.h
	var in fuseBuf
	in = in.u64(h.fh).u64(uint64(off)).u64(uint64(n)).u32(uint32(mode)).u32(0)
	_, err := h.c.call(t, fuseFallocate, h.fn.id, in)
	if err == ENOSYS {
		return errno(EOPNOTSUPP)
	}
	if err != nil {
		return errno(err)
	}
	if mode&FALLOC_FL_KEEP_SIZE == 0 {
		h.fn.grow(off + n)
	}
	h.fn.stale()
	t.P.k.fileEvent(f.n, file.at, IN_MODIFY)
	return 0
}

// fuseStatfs fills a struct statfs from STATFS.
func (t *Thread) fuseStatfs(n *vfs.Inode, buf uint64) uint64 {
	fn := fuseNodeOf(n)
	out, err := fn.c.call(t, fuseStatfs, fn.id, nil)
	if err != nil {
		return errno(err)
	}
	if len(out) < 48 {
		return errno(EIO)
	}
	le := binary.LittleEndian
	b := make([]byte, 120)
	le.PutUint64(b[0:], 0x65735546) // FUSE_SUPER_MAGIC
	le.PutUint64(b[8:], uint64(le.Uint32(out[40:])))
	copy(b[16:56], out[:40]) // blocks, bfree, bavail, files, ffree
	le.PutUint64(b[64:], uint64(le.Uint32(out[44:])))
	frsize := uint64(le.Uint32(out[40:]))
	if len(out) >= 52 && le.Uint32(out[48:]) != 0 {
		frsize = uint64(le.Uint32(out[48:]))
	}
	le.PutUint64(b[72:], frsize)
	return errno(t.P.MM.CopyOut(buf, b))
}

// fuseXattr is an xattr call on a FUSE file system: the daemon has them,
// but the SELinux label, which is the kernel's. ok is false for that.
func (t *Thread) fuseXattr(nr uint64, n *vfs.Inode, name string, a1, a2, a3, a4 uint64) (r uint64, ok bool) {
	fn := fuseNodeOf(n)
	c := fn.c
	if name == "security.selinux" {
		return 0, false
	}
	fail := func(err error) (uint64, bool) {
		if err == ENOSYS {
			err = EOPNOTSUPP
		}
		return errno(err), true
	}
	switch nr {
	case SYS_GETXATTR, SYS_LGETXATTR, SYS_FGETXATTR, SYS_LISTXATTR, SYS_LLISTXATTR, SYS_FLISTXATTR:
		op, buf, size := uint32(fuseGetxattr), a2, a3
		in := fuseBuf(nil).u32(uint32(min(size, 1<<16))).u32(0).str(name)
		if nr == SYS_LISTXATTR || nr == SYS_LLISTXATTR || nr == SYS_FLISTXATTR {
			op, buf, size = fuseListxattr, a1, a2
			in = fuseBuf(nil).u32(uint32(min(size, 1<<16))).u32(0)
		}
		out, err := c.call(t, op, fn.id, in)
		if err != nil {
			return fail(err)
		}
		if size == 0 {
			if len(out) < 8 {
				return errno(EIO), true
			}
			return uint64(binary.LittleEndian.Uint32(out)), true
		}
		if uint64(len(out)) > size {
			return errno(ERANGE), true
		}
		return errno2(uint64(len(out)), t.P.MM.CopyOut(buf, out)), true
	case SYS_SETXATTR, SYS_LSETXATTR, SYS_FSETXATTR:
		if a3 > 65536 {
			return errno(E2BIG), true
		}
		v := make([]byte, a3)
		if err := t.P.MM.CopyIn(a2, v); err != nil {
			return errno(EFAULT), true
		}
		in := fuseBuf(nil).u32(uint32(a3)).u32(uint32(a4)).str(name)
		if _, err := c.call(t, fuseSetxattr, fn.id, append(in, v...)); err != nil {
			return fail(err)
		}
	default:
		if _, err := c.call(t, fuseRemovexattr, fn.id, fuseBuf(nil).str(name)); err != nil {
			return fail(err)
		}
	}
	fn.stale()
	t.P.k.fileEvent(n, t.at, IN_ATTRIB)
	return 0, true
}

// fuseMount makes the file system of mount -t fuse with its options: fd=,
// rootmode=, user_id= and group_id= are needed; default_permissions,
// allow_other and max_read= are known; the rest (SELinux's context= and
// fscontext=, blksize=) changes nothing here.
func (t *Thread) fuseMount(data string) (*vfs.Inode, *fuseConn, error) {
	k := t.P.k
	c := k.newFuseConn()
	fd, rootMode := -1, uint32(0)
	var have uint
	for _, o := range strings.Split(data, ",") {
		key, v, _ := strings.Cut(o, "=")
		num := func(base int) uint32 {
			n, err := strconv.ParseUint(v, base, 32)
			if err != nil {
				return ^uint32(0)
			}
			return uint32(n)
		}
		switch key {
		case "fd":
			fd = int(int32(num(10)))
			have |= 1
		case "rootmode":
			rootMode = num(8)
			have |= 2
		case "user_id":
			c.userID = num(10)
			have |= 4
		case "group_id":
			c.groupID = num(10)
			have |= 8
		case "default_permissions":
			c.defaultPerms = true
		case "allow_other":
			c.allowOther = true
		case "max_read":
			c.maxReadOpt = num(10)
		}
	}
	if have != 15 || rootMode&S_IFMT != S_IFDIR || fd < 0 {
		return nil, nil, EINVAL
	}
	f, err := t.getFile(fd)
	if err != nil {
		return nil, nil, EINVAL
	}
	defer f.DecRef()
	d := fuseDevOf(f)
	if d == nil {
		return nil, nil, EINVAL
	}
	c.fs = vfs.NewFS("")
	c.fs.Remote = c
	root := vfs.NewDir(c.fs, rootMode&0o7777)
	root.UID, root.GID = c.userID, c.groupID
	rn := &fuseNode{c: c, id: fuseRootID, dents: map[string]time.Time{}, neg: map[string]time.Time{}}
	root.Remote = rn
	c.root = root
	if err := d.bind(c); err != nil {
		return nil, nil, err
	}
	c.ns = t.P.mounts.Load()
	c.init()
	return root, c, nil
}

// fuseMountOpts are the options that /proc/mounts shows.
func fuseMountOpts(flags uint64, c *fuseConn) string {
	var b strings.Builder
	b.WriteString(map[bool]string{true: "ro", false: "rw"}[flags&msRdonly != 0])
	for _, f := range []struct {
		bit  uint64
		name string
	}{{2, "nosuid"}, {4, "nodev"}, {8, "noexec"}, {1 << 10, "noatime"}} {
		if flags&f.bit != 0 {
			b.WriteString("," + f.name)
		}
	}
	if flags&(1<<10) == 0 {
		b.WriteString(",relatime")
	}
	b.WriteString(",user_id=" + strconv.FormatUint(uint64(c.userID), 10) + ",group_id=" + strconv.FormatUint(uint64(c.groupID), 10))
	if c.defaultPerms {
		b.WriteString(",default_permissions")
	}
	if c.allowOther {
		b.WriteString(",allow_other")
	}
	if c.maxReadOpt > 0 {
		b.WriteString(",max_read=" + strconv.FormatUint(uint64(c.maxReadOpt), 10))
	}
	return b.String()
}

// fuseRoot is the connection whose root n is, or nil.
func fuseRoot(n *vfs.Inode) *fuseConn {
	if fn := fuseNodeOf(n); fn != nil && fn.id == fuseRootID && fn.c.root == n {
		return fn.c
	}
	return nil
}

// stat puts what the daemon says of the inode number and the blocks into s.
func (fn *fuseNode) stat(s *Stat) {
	fn.mu.Lock()
	defer fn.mu.Unlock()
	if fn.ino != 0 {
		s.Ino = fn.ino
	}
	if fn.attrUntil.IsZero() && fn.ino == 0 {
		return // not heard of yet (the root before GETATTR)
	}
	s.Blocks = int64(fn.blocks)
	if fn.blksize != 0 {
		s.Blksize = int32(fn.blksize)
	}
}

// fuseSnapshot is what a mapping of a FUSE file shows: its contents when it
// was mapped. A fault cannot ask the daemon: it holds the address space,
// which the daemon's own threads may need to answer (a daemon that maps
// its own files), as Linux's page cache would not.
type fuseSnapshot struct {
	off int64
	b   []byte
}

func (s *fuseSnapshot) InMemory() bool { return true }

func (s *fuseSnapshot) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	if i := off - s.off; i >= 0 && i < int64(len(s.b)) {
		n = copy(p, s.b[i:])
	}
	clear(p[n:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// fuseMmap reads what a mapping of f shows. Shared writable mappings are
// refused with ENODEV, as Linux does for FUSE files without its page cache
// (direct I/O): what is stored would not reach the daemon.
func (t *Thread) fuseMmap(f *fuseFile, typ, prot int, off, length uint64) (*fuseSnapshot, error) {
	if typ != mm.MAP_PRIVATE && prot&mm.PROT_WRITE != 0 {
		return nil, ENODEV
	}
	c := f.h.c
	if err := c.getattr(t, f.n, false); err != nil {
		return nil, err
	}
	size := uint64(max(f.n.Size(), 0))
	s := &fuseSnapshot{off: int64(off)}
	if off < size {
		s.b = make([]byte, min(length, size-off))
		n, err := c.read(t, f.h, s.b, int64(off))
		if err != nil {
			return nil, err
		}
		s.b = s.b[:n]
	}
	return s, nil
}
