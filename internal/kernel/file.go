package kernel

import (
	"sync"
	"sync/atomic"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// Poll events.
const (
	POLLIN     = 0x001
	POLLPRI    = 0x002
	POLLOUT    = 0x004
	POLLERR    = 0x008
	POLLHUP    = 0x010
	POLLNVAL   = 0x020
	POLLRDNORM = 0x040
	POLLWRNORM = 0x100
	POLLRDHUP  = 0x2000
)

// WaitQueue lets blocked threads (and epoll) wait for readiness changes.
type WaitQueue struct {
	mu      sync.Mutex
	waiters map[chan struct{}]waiter
}

// waiter is how a subscriber wants to be woken.
type waiter struct {
	// mask is the events that wake it, as the key of a Linux wakeup; 0: all.
	mask uint32
	// waiting is set for an exclusive waiter (EPOLLEXCLUSIVE): a wakeup wakes
	// one of them, one that waits if any does.
	waiting func() bool
}

func (q *WaitQueue) Subscribe(ch chan struct{}) { q.subscribe(ch, waiter{}) }

// SubscribeMask subscribes ch to the wakeups for events in mask only.
func (q *WaitQueue) SubscribeMask(ch chan struct{}, mask uint32) { q.subscribe(ch, waiter{mask: mask}) }

// SubscribeExclusive subscribes ch as an exclusive waiter for mask.
func (q *WaitQueue) SubscribeExclusive(ch chan struct{}, mask uint32, waiting func() bool) {
	q.subscribe(ch, waiter{mask, waiting})
}

func (q *WaitQueue) subscribe(ch chan struct{}, w waiter) {
	q.mu.Lock()
	if q.waiters == nil {
		q.waiters = map[chan struct{}]waiter{}
	}
	q.waiters[ch] = w
	q.mu.Unlock()
}

func (q *WaitQueue) Unsubscribe(ch chan struct{}) {
	q.mu.Lock()
	delete(q.waiters, ch)
	q.mu.Unlock()
}

// Notify wakes every subscriber (non-blocking; channels have capacity 1).
func (q *WaitQueue) Notify() { q.NotifyMask(^uint32(0)) }

// NotifyMask wakes the subscribers for any of the events in mask: those of
// all events, and of the exclusive ones one, as Linux's wake_up with a key.
func (q *WaitQueue) NotifyMask(mask uint32) {
	q.mu.Lock()
	var idle chan struct{} // an exclusive waiter that does not wait now
	woke := false
	for ch, w := range q.waiters {
		if w.mask != 0 && w.mask&mask == 0 {
			continue
		}
		if w.waiting != nil {
			if woke {
				continue
			}
			if !w.waiting() {
				if idle == nil {
					idle = ch
				}
				continue
			}
			woke = true
		}
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	if !woke && idle != nil {
		// None waits: the event is left with one, for its next wait.
		select {
		case idle <- struct{}{}:
		default:
		}
	}
	q.mu.Unlock()
}

// FileOps is implemented by every kind of open file. Embed fileBase to get
// default (unsupported) behaviour.
type FileOps interface {
	Read(t *Thread, f *File, p []byte) (int, error)
	Write(t *Thread, f *File, p []byte) (int, error)
	Pread(t *Thread, f *File, p []byte, off int64) (int, error)
	Pwrite(t *Thread, f *File, p []byte, off int64) (int, error)
	Seek(f *File, off int64, whence int) (int64, error)
	Stat(f *File) (Stat, error)
	Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error)
	Readiness(mask uint32) uint32
	Queue() *WaitQueue
	Release()
}

// Stat is the kernel's view of struct stat.
type Stat struct {
	Dev, Ino            uint64
	Mode                uint32
	Nlink               uint32
	UID, GID            uint32
	Rdev                uint64
	Size                int64
	Blksize             int32
	Blocks              int64
	Atime, Mtime, Ctime int64 // ns
}

type fileBase struct{}

func (fileBase) Read(*Thread, *File, []byte) (int, error)  { return 0, EINVAL }
func (fileBase) Write(*Thread, *File, []byte) (int, error) { return 0, EINVAL }
func (fileBase) Pread(*Thread, *File, []byte, int64) (int, error) {
	return 0, ESPIPE
}
func (fileBase) Pwrite(*Thread, *File, []byte, int64) (int, error) {
	return 0, ESPIPE
}
func (fileBase) Seek(*File, int64, int) (int64, error) { return 0, ESPIPE }
func (fileBase) Stat(*File) (Stat, error) {
	return Stat{Mode: S_IFIFO | 0o600, Nlink: 1, Blksize: 4096}, nil
}
func (fileBase) Ioctl(*Thread, *File, uint64, uint64) (uint64, error) { return 0, ENOTTY }
func (fileBase) Readiness(mask uint32) uint32                         { return mask & (POLLIN | POLLOUT) }
func (fileBase) Queue() *WaitQueue                                    { return nil }
func (fileBase) Release()                                             {}

// File is an open file description.
type File struct {
	Ops   FileOps
	Inode *vfs.Inode // may be nil for anonymous files
	Path  string     // for /proc/self/fd
	k     *Kernel    // of files opened by path, for inotify; else nil
	at    dirEntry
	flags atomic.Uint32
	mu    sync.Mutex
	Off   int64
	refs  atomic.Int32
	// epoll instances watching this file. They hold no reference: like on
	// Linux, closing the last descriptor removes the file from them.
	watchMu  sync.Mutex
	watchers map[*epollFile]struct{}
	// Directory iteration state.
	dirNames []string
	// locks is set once the file has had an OFD or flock lock, which go
	// with the last descriptor.
	locks atomic.Pointer[lockTable]
	// anon is the inode that an anonymous file (Inode nil) is locked on,
	// as Linux's anon_inode that files of a kind share; nil: it cannot be
	// locked (every lock succeeds).
	anon *vfs.Inode
	// Signal-driven I/O (async.go).
	asyncMu   sync.Mutex
	own       fileOwner
	asyncStop chan struct{} // set while O_ASYNC is on
	// created is set for a file that open made (F_CREATED_QUERY).
	created bool
	// leased is set once the file has had a lease (lease.go).
	leased atomic.Bool
}

func NewFile(ops FileOps, ino *vfs.Inode, flags int, path string) *File {
	f := &File{Ops: ops, Inode: ino, Path: path}
	f.flags.Store(uint32(flags &^ O_CLOEXEC))
	f.refs.Store(1)
	return f
}

func (f *File) Flags() int     { return int(f.flags.Load()) }
func (f *File) SetFlags(v int) { f.flags.Store(uint32(v)) }
func (f *File) NonBlock() bool { return f.Flags()&O_NONBLOCK != 0 }
func (f *File) Readable() bool { a := f.Flags() & O_ACCMODE; return a == O_RDONLY || a == O_RDWR }
func (f *File) Writable() bool { a := f.Flags() & O_ACCMODE; return a == O_WRONLY || a == O_RDWR }
func (f *File) IncRef() *File  { f.refs.Add(1); return f }
func (f *File) DecRef() {
	if f.refs.Add(-1) == 0 {
		f.watchMu.Lock()
		ws := f.watchers
		f.watchers = nil
		f.watchMu.Unlock()
		for e := range ws {
			e.forget(f)
		}
		if lt := f.locks.Load(); lt != nil {
			lt.fileReleased(f)
		}
		f.setAsync(nil, 0, false)
		f.dropLeases()
		f.Ops.Release()
		if f.k != nil {
			ev := uint32(IN_CLOSE_NOWRITE)
			if f.Writable() {
				ev = IN_CLOSE_WRITE
			}
			f.k.fileEvent(f.Inode, f.at, ev)
		}
	}
}

func (f *File) addWatcher(e *epollFile) {
	f.watchMu.Lock()
	if f.watchers == nil {
		f.watchers = map[*epollFile]struct{}{}
	}
	f.watchers[e] = struct{}{}
	f.watchMu.Unlock()
}

func (f *File) removeWatcher(e *epollFile) {
	f.watchMu.Lock()
	delete(f.watchers, e)
	f.watchMu.Unlock()
}

type fdEntry struct {
	f       *File
	cloexec bool
}

// FDTable is a process's descriptor table (shared with CLONE_FILES).
type FDTable struct {
	mu  sync.Mutex
	fds map[int]fdEntry
	// free is a descriptor below which all are open, so that Install need
	// not look at them again: a process with a million descriptors open
	// would take a million steps for each new one. 0 is always right.
	free int
	refs atomic.Int32
	// locks are the file locks of the kernel: closing a descriptor releases
	// the table's POSIX locks on the file. nil outside a kernel.
	locks *lockTable
}

// drop closes a descriptor of f that the table no longer has.
// flusher is what a file does at each close of a descriptor of it, not
// only the last (Linux's flush in file_operations, from filp_close).
type flusher interface{ Flush() }

func (t *FDTable) drop(f *File) {
	t.locks.closed(t, f)
	if fl, ok := f.Ops.(flusher); ok {
		fl.Flush()
	}
	f.DecRef()
}

func NewFDTable() *FDTable {
	t := &FDTable{fds: map[int]fdEntry{}}
	t.refs.Store(1)
	return t
}

func (t *FDTable) Get(fd int) (*File, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.fds[fd]
	if !ok {
		return nil, EBADF
	}
	return e.f.IncRef(), nil
}

// Install puts f at the lowest free fd >= min. It takes over the caller's ref.
func (t *FDTable) Install(f *File, min int, cloexec bool, limit int) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	from := max(min, t.free)
	for fd := from; fd < limit; fd++ {
		if _, ok := t.fds[fd]; !ok {
			t.fds[fd] = fdEntry{f, cloexec}
			if from == t.free {
				t.free = fd + 1
			}
			return fd, nil
		}
	}
	if from == t.free {
		t.free = limit
	}
	f.DecRef()
	return -1, EMFILE
}

// FDs is the descriptor table of the thread: the process's, unless the
// thread has one of its own.
func (t *Thread) FDs() *FDTable {
	if t.fds != nil {
		return t.fds
	}
	return t.P.FDs
}

// newFD gives f the lowest free descriptor of the process and returns it as
// the system calls that make a file do.
func (t *Thread) newFD(f *File, cloexec bool) uint64 {
	fd, err := t.FDs().Install(f, 0, cloexec, t.P.fdLimit())
	if err != nil {
		return errno(err)
	}
	return uint64(fd)
}

// InstallAt replaces fd (dup2 semantics). Takes over the caller's ref.
func (t *FDTable) InstallAt(fd int, f *File, cloexec bool) {
	t.mu.Lock()
	old, ok := t.fds[fd]
	t.fds[fd] = fdEntry{f, cloexec}
	t.mu.Unlock()
	if ok {
		t.drop(old.f)
	}
}

func (t *FDTable) Close(fd int) error {
	t.mu.Lock()
	e, ok := t.fds[fd]
	delete(t.fds, fd)
	t.free = min(t.free, fd)
	t.mu.Unlock()
	if !ok {
		return EBADF
	}
	t.drop(e.f)
	return nil
}

func (t *FDTable) CloseRange(lo, hi int, cloexecOnly bool) {
	t.mu.Lock()
	var drop []*File
	for fd, e := range t.fds {
		if fd >= lo && fd <= hi {
			if cloexecOnly {
				e.cloexec = true
				t.fds[fd] = e
				continue
			}
			drop = append(drop, e.f)
			delete(t.fds, fd)
			t.free = min(t.free, fd)
		}
	}
	t.mu.Unlock()
	for _, f := range drop {
		t.drop(f)
	}
}

func (t *FDTable) CloExec(fd int) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.fds[fd]
	if !ok {
		return false, EBADF
	}
	return e.cloexec, nil
}

func (t *FDTable) SetCloExec(fd int, v bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.fds[fd]
	if !ok {
		return EBADF
	}
	e.cloexec = v
	t.fds[fd] = e
	return nil
}

// Fork duplicates the table.
func (t *FDTable) Fork() *FDTable {
	n := NewFDTable()
	n.locks = t.locks
	t.mu.Lock()
	for fd, e := range t.fds {
		n.fds[fd] = fdEntry{e.f.IncRef(), e.cloexec}
	}
	t.mu.Unlock()
	return n
}

// Exec closes close-on-exec descriptors.
func (t *FDTable) Exec() {
	t.mu.Lock()
	var drop []*File
	for fd, e := range t.fds {
		if e.cloexec {
			drop = append(drop, e.f)
			delete(t.fds, fd)
			t.free = min(t.free, fd)
		}
	}
	t.mu.Unlock()
	for _, f := range drop {
		t.drop(f)
	}
}

// Release drops one table reference, closing everything on the last one.
func (t *FDTable) Release() {
	if t.refs.Add(-1) != 0 {
		return
	}
	t.mu.Lock()
	fds := t.fds
	t.fds = map[int]fdEntry{}
	t.free = 0
	t.mu.Unlock()
	for _, e := range fds {
		t.drop(e.f)
	}
}

// List returns open fds (for /proc/self/fd).
func (t *FDTable) List() map[int]*File {
	t.mu.Lock()
	defer t.mu.Unlock()
	m := make(map[int]*File, len(t.fds))
	for fd, e := range t.fds {
		m[fd] = e.f
	}
	return m
}
