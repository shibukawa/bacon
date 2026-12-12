//go:build windows

package kernel

import (
	"encoding/binary"
	"sync"
	"sync/atomic"

	. "github.com/shibukawa/tct/internal/linux"
	"github.com/shibukawa/tct/internal/vfs"
)

// inotify. System calls report what they do to files here, and bind mounts
// report what Windows programs do (HostChanged).

const (
	IN_ACCESS        = 0x1
	IN_MODIFY        = 0x2
	IN_ATTRIB        = 0x4
	IN_CLOSE_WRITE   = 0x8
	IN_CLOSE_NOWRITE = 0x10
	IN_OPEN          = 0x20
	IN_MOVED_FROM    = 0x40
	IN_MOVED_TO      = 0x80
	IN_CREATE        = 0x100
	IN_DELETE        = 0x200
	IN_DELETE_SELF   = 0x400
	IN_MOVE_SELF     = 0x800
	IN_ALL_EVENTS    = 0xfff
	IN_Q_OVERFLOW    = 0x4000
	IN_IGNORED       = 0x8000
	IN_ONLYDIR       = 0x1000000
	IN_DONT_FOLLOW   = 0x2000000
	IN_EXCL_UNLINK   = 0x4000000
	IN_MASK_CREATE   = 0x10000000
	IN_MASK_ADD      = 0x20000000
	IN_ISDIR         = 0x40000000
	IN_ONESHOT       = 0x80000000

	inotifyMaxQueued = 16384 // fs.inotify.max_queued_events
)

// dirEntry says by which name a file was reached. Files do not know their
// directories, but watches of a directory report changes of the files in it.
type dirEntry struct {
	dir  *vfs.Inode // nil if unknown
	name string
}

// fileWatches holds the watches of a container.
type fileWatches struct {
	n       atomic.Int32 // number of watches; 0 makes notifications free
	mu      sync.Mutex   // guards everything below, also in the instances
	byInode map[*vfs.Inode]map[*inotifyWatch]struct{}
	cookie  uint32
}

type inotifyWatch struct {
	in   *inotifyFile
	wd   int32
	ino  *vfs.Inode
	mask uint32
}

type inotifyEvent struct {
	wd           int32
	mask, cookie uint32
	name         string
}

func (e inotifyEvent) size() int {
	if e.name == "" {
		return 16
	}
	return 16 + (len(e.name)+16)&^15 // at least one NUL, in units of 16
}

// inotifyFile is an inotify instance.
type inotifyFile struct {
	fileBase
	k       *Kernel
	watches map[int32]*inotifyWatch
	lastWD  int32
	queue   []inotifyEvent
	q       WaitQueue
}

func (t *Thread) sysInotifyInit(flags int) uint64 {
	if flags&^(O_NONBLOCK|O_CLOEXEC) != 0 {
		return errno(EINVAL)
	}
	in := &inotifyFile{k: t.P.k, watches: map[int32]*inotifyWatch{}}
	f := NewFile(in, nil, O_RDONLY|flags&O_NONBLOCK, "anon_inode:inotify")
	fd, err := t.P.FDs.Install(f, 0, flags&O_CLOEXEC != 0, t.P.fdLimit())
	if err != nil {
		return errno(err)
	}
	return uint64(fd)
}

func (t *Thread) inotifyFD(fd int) (*inotifyFile, *File, error) {
	f, err := t.getFile(fd)
	if err != nil {
		return nil, nil, err
	}
	in, ok := f.Ops.(*inotifyFile)
	if !ok {
		f.DecRef()
		return nil, nil, EINVAL
	}
	return in, f, nil
}

func (t *Thread) sysInotifyAddWatch(fd int, pathname uint64, mask uint32) uint64 {
	if mask&IN_ALL_EVENTS == 0 || mask&IN_MASK_ADD != 0 && mask&IN_MASK_CREATE != 0 {
		return errno(EINVAL)
	}
	in, f, err := t.inotifyFD(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	p, err := t.str(pathname)
	if err != nil {
		return errno(err)
	}
	n, err := t.lookupAt(AT_FDCWD, p, mask&IN_DONT_FOLLOW == 0, 0)
	if err != nil {
		return errno(err)
	}
	if mask&IN_ONLYDIR != 0 && !n.IsDir() {
		return errno(ENOTDIR)
	}
	if err := t.access(n, 4); err != nil {
		return errno(err)
	}
	if n.IsDir() && n.Host != "" {
		n.Names() // changes on the host are found by comparing with this
	}
	wd, err := in.add(n, mask)
	if err != nil {
		return errno(err)
	}
	return uint64(wd)
}

func (in *inotifyFile) add(n *vfs.Inode, mask uint32) (int32, error) {
	fw := &in.k.watches
	fw.mu.Lock()
	defer fw.mu.Unlock()
	for w := range fw.byInode[n] {
		if w.in != in {
			continue
		}
		if mask&IN_MASK_CREATE != 0 {
			return 0, EEXIST
		}
		if mask&IN_MASK_ADD != 0 {
			mask |= w.mask
		}
		w.mask = mask
		return w.wd, nil
	}
	in.lastWD++
	w := &inotifyWatch{in: in, wd: in.lastWD, ino: n, mask: mask}
	fw.insert(w)
	return w.wd, nil
}

// insert adds a new watch. fw.mu is held.
func (fw *fileWatches) insert(w *inotifyWatch) {
	w.in.watches[w.wd] = w
	n := w.ino
	if fw.byInode == nil {
		fw.byInode = map[*vfs.Inode]map[*inotifyWatch]struct{}{}
	}
	if fw.byInode[n] == nil {
		fw.byInode[n] = map[*inotifyWatch]struct{}{}
	}
	fw.byInode[n][w] = struct{}{}
	fw.n.Add(1)
}

func (t *Thread) sysInotifyRmWatch(fd int, wd int32) uint64 {
	in, f, err := t.inotifyFD(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	fw := &in.k.watches
	fw.mu.Lock()
	defer fw.mu.Unlock()
	w := in.watches[wd]
	if w == nil {
		return errno(EINVAL)
	}
	fw.remove(w)
	w.in.push(inotifyEvent{wd: wd, mask: IN_IGNORED})
	return 0
}

// remove deletes a watch. fw.mu is held.
func (fw *fileWatches) remove(w *inotifyWatch) {
	delete(w.in.watches, w.wd)
	delete(fw.byInode[w.ino], w)
	if len(fw.byInode[w.ino]) == 0 {
		delete(fw.byInode, w.ino)
	}
	fw.n.Add(-1)
}

// push queues an event. fw.mu is held.
func (in *inotifyFile) push(e inotifyEvent) {
	if n := len(in.queue); n > 0 && in.queue[n-1] == e {
		return
	} else if n == inotifyMaxQueued {
		return
	} else if n == inotifyMaxQueued-1 {
		e = inotifyEvent{wd: -1, mask: IN_Q_OVERFLOW}
	}
	in.queue = append(in.queue, e)
	in.q.Notify()
}

// send reports an event to the watches of n. fw.mu is held.
func (fw *fileWatches) send(n *vfs.Inode, ev, cookie uint32, name string) {
	for w := range fw.byInode[n] {
		if w.mask&ev&IN_ALL_EVENTS == 0 {
			continue
		}
		w.in.push(inotifyEvent{w.wd, ev, cookie, name})
		if w.mask&IN_ONESHOT != 0 {
			fw.remove(w)
			w.in.push(inotifyEvent{wd: w.wd, mask: IN_IGNORED})
		}
	}
}

func dirBit(n *vfs.Inode) uint32 {
	if n.IsDir() {
		return IN_ISDIR
	}
	return 0
}

// fileEvent reports something done to the file n reached by e: to its own
// watches and to those of the directory, if e is still right.
func (k *Kernel) fileEvent(n *vfs.Inode, e dirEntry, ev uint32) {
	fw := &k.watches
	if fw.n.Load() == 0 || n == nil {
		return
	}
	inDir := e.dir != nil && e.dir.HasEntry(e.name, n)
	ev |= dirBit(n)
	fw.mu.Lock()
	defer fw.mu.Unlock()
	if inDir {
		fw.send(e.dir, ev, 0, e.name)
	}
	fw.send(n, ev, 0, "")
}

// entryEvent reports that the entry name of dir, for n, came or went.
func (k *Kernel) entryEvent(dir *vfs.Inode, name string, n *vfs.Inode, ev uint32) {
	fw := &k.watches
	if fw.n.Load() == 0 {
		return
	}
	fw.mu.Lock()
	defer fw.mu.Unlock()
	fw.send(dir, ev|dirBit(n), 0, name)
}

// removed reports that the entry name of dir was deleted.
func (k *Kernel) removed(dir *vfs.Inode, name string, n *vfs.Inode) {
	if k.watches.n.Load() == 0 {
		return
	}
	k.entryEvent(dir, name, n, IN_DELETE)
	k.unlinked(n)
}

// unlinked reports that n lost a name. The last one ends its watches; unlike
// on Linux that does not wait until the file is closed.
func (k *Kernel) unlinked(n *vfs.Inode) {
	fw := &k.watches
	if fw.n.Load() == 0 {
		return
	}
	if !n.IsDir() {
		k.fileEvent(n, dirEntry{}, IN_ATTRIB)
		if n.Nlink > 0 {
			return
		}
	}
	fw.mu.Lock()
	defer fw.mu.Unlock()
	fw.send(n, IN_DELETE_SELF, 0, "")
	for w := range fw.byInode[n] {
		fw.remove(w)
		w.in.push(inotifyEvent{wd: w.wd, mask: IN_IGNORED})
	}
}

// renamed reports that n moved from one entry to another, replacing old
// (which may be nil).
func (k *Kernel) renamed(from, to dirEntry, n, old *vfs.Inode) {
	fw := &k.watches
	if fw.n.Load() == 0 {
		return
	}
	fw.mu.Lock()
	fw.cookie++
	fw.send(from.dir, IN_MOVED_FROM|dirBit(n), fw.cookie, from.name)
	fw.send(to.dir, IN_MOVED_TO|dirBit(n), fw.cookie, to.name)
	fw.send(n, IN_MOVE_SELF, 0, "")
	fw.mu.Unlock()
	if old != nil {
		k.unlinked(old)
	}
}

// HostChanged handles changes of a bind mount by Windows programs
// (vfs.HostNotify).
func (k *Kernel) HostChanged(dir *vfs.Inode, name string, n *vfs.Inode, ev vfs.HostEvent) {
	k.enter()
	defer k.leave()
	e := dirEntry{dir, name}
	switch ev {
	case vfs.HostCreated:
		k.entryEvent(dir, name, n, IN_CREATE)
		if n.IsReg() {
			// Programs waiting for the end of a write need to see one.
			if n.Size() > 0 {
				k.fileEvent(n, e, IN_MODIFY)
			}
			k.fileEvent(n, e, IN_CLOSE_WRITE)
		}
	case vfs.HostRemoved:
		k.entryEvent(dir, name, n, IN_DELETE)
		k.gone(n)
	case vfs.HostModified:
		k.hostWritten(n)
		k.fileEvent(n, e, IN_MODIFY)
		k.fileEvent(n, e, IN_CLOSE_WRITE)
	}
}

// gone ends the watches in a tree that the host removed or moved away.
func (k *Kernel) gone(n *vfs.Inode) {
	if k.watches.n.Load() == 0 {
		return
	}
	if n.IsDir() {
		for _, c := range n.Loaded() {
			k.gone(c)
		}
	}
	k.unlinked(n)
}

// hostWritten makes mappings see a file that changed on the host.
func (k *Kernel) hostWritten(n *vfs.Inode) {
	k.M.Mem.ImageInvalidate(n.Ino, 0, -1)
	if k.sharedObject(n) == nil {
		return
	}
	k.fileTruncated(n, n.Size())
	buf := make([]byte, 1<<20)
	for off := int64(0); ; {
		c, err := n.Contents().ReadAt(buf, off)
		k.fileWritten(n, buf[:c], off)
		off += int64(c)
		if err != nil || c == 0 {
			return
		}
	}
}

func (in *inotifyFile) Queue() *WaitQueue { return &in.q }

func (in *inotifyFile) Readiness(mask uint32) uint32 {
	fw := &in.k.watches
	fw.mu.Lock()
	defer fw.mu.Unlock()
	if len(in.queue) > 0 {
		return mask & (POLLIN | POLLRDNORM)
	}
	return 0
}

func (in *inotifyFile) Read(t *Thread, f *File, p []byte) (int, error) {
	ch := make(chan struct{}, 1)
	in.q.Subscribe(ch)
	defer in.q.Unsubscribe(ch)
	for {
		if n, err := in.take(p); n > 0 || err != nil {
			return n, err
		}
		if f.NonBlock() {
			return 0, EAGAIN
		}
		if err := t.Block(ch, -1); err == EINTR {
			return 0, ERESTARTSYS
		}
	}
}

// take moves the queued events that fit into p.
func (in *inotifyFile) take(p []byte) (int, error) {
	fw := &in.k.watches
	fw.mu.Lock()
	defer fw.mu.Unlock()
	off, i := 0, 0
	for ; i < len(in.queue) && off+in.queue[i].size() <= len(p); i++ {
		e := in.queue[i]
		b := p[off : off+e.size()]
		clear(b)
		le := binary.LittleEndian
		le.PutUint32(b[0:], uint32(e.wd))
		le.PutUint32(b[4:], e.mask)
		le.PutUint32(b[8:], e.cookie)
		le.PutUint32(b[12:], uint32(len(b)-16))
		copy(b[16:], e.name)
		off += len(b)
	}
	if i == 0 && len(in.queue) > 0 {
		return 0, EINVAL
	}
	if in.queue = in.queue[i:]; len(in.queue) == 0 {
		in.queue = nil
	}
	return off, nil
}

func (in *inotifyFile) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	if cmd != FIONREAD {
		return 0, ENOTTY
	}
	fw := &in.k.watches
	fw.mu.Lock()
	n := 0
	for _, e := range in.queue {
		n += e.size()
	}
	fw.mu.Unlock()
	return 0, t.P.MM.CopyOut(arg, binary.LittleEndian.AppendUint32(nil, uint32(n)))
}

func (in *inotifyFile) Release() {
	fw := &in.k.watches
	fw.mu.Lock()
	defer fw.mu.Unlock()
	for _, w := range in.watches {
		fw.remove(w)
	}
}
