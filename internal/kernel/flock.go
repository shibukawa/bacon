package kernel

import (
	"cmp"
	"encoding/binary"
	"math"
	"slices"
	"sync"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// File locks: flock(2), POSIX record locks and open file description (OFD)
// record locks (fcntl(2) F_SETLK and friends), with the semantics of Linux.
//
//   - flock locks belong to the open file description: dup and fork share
//     them, and they go away when the last reference to the description does.
//   - POSIX record locks belong to the process, or rather (as on Linux) to its
//     descriptor table: threads share them, fork does not pass them on, and
//     closing any descriptor of the inode drops all of the table's locks on it.
//   - OFD locks are record locks owned by the open file description. They and
//     POSIX locks see each other; flock locks are separate.
//
// The locks of an inode live in its Locks field. A container is one kernel
// and its inodes are its own, so the locks are those of the container. Files
// without an inode (pipes and sockets made by pipe2 and socket) cannot be
// reached by another open: locking them always succeeds.
//
// Bind-mounted host files are not locked on the host. Every container runs in
// a process of its own, but the host file of a bind mount is one descriptor
// shared by all guest files of the inode and reopened when needed
// (vfs.HostData): host POSIX locks would vanish with each of those closes, and
// macOS has no OFD locks.

// Lock types of struct flock.
const (
	F_RDLCK = 0
	F_WRLCK = 1
	F_UNLCK = 2
)

// flock(2) operations.
const (
	LOCK_SH = 1
	LOCK_EX = 2
	LOCK_NB = 4
	LOCK_UN = 8
)

const offsetMax = math.MaxInt64

type flockHold struct {
	f    *File
	excl bool
}

// rangeLock is a record lock on the bytes start..end (inclusive).
type rangeLock struct {
	owner      any // *FDTable (POSIX) or *File (OFD)
	write      bool
	start, end int64
	pid        int // POSIX: the process that set it
}

func (r *rangeLock) ofd() bool { _, ok := r.owner.(*File); return ok }

func (r *rangeLock) conflicts(owner any, write bool, start, end int64) bool {
	return r.owner != owner && (r.write || write) && r.start <= end && start <= r.end
}

// inodeLocks are the locks of one inode.
type inodeLocks struct {
	mu     sync.Mutex
	flocks []flockHold
	ranges []rangeLock
	q      WaitQueue // notified when a lock goes or gets weaker
}

var locksMu sync.Mutex // creates Inode.Locks

// inodeLocksOf returns the locks of n, creating them if create is set; nil
// if there are none.
func inodeLocksOf(n *vfs.Inode, create bool) *inodeLocks {
	if n == nil {
		return nil
	}
	locksMu.Lock()
	defer locksMu.Unlock()
	l, _ := n.Locks.(*inodeLocks)
	if l == nil && create {
		l = &inodeLocks{}
		n.Locks = l
	}
	return l
}

// posixWaits records which descriptor table waits for a lock of which other
// one, to find deadlocks (F_SETLKW fails with EDEADLK instead).
var posixWaits struct {
	sync.Mutex
	m map[*FDTable]*FDTable
}

// waitPosix notes that me is going to wait for a lock of owner, unless that
// would close a cycle of waiting processes.
func waitPosix(me, owner *FDTable) error {
	posixWaits.Lock()
	defer posixWaits.Unlock()
	cur := owner
	for range 16 { // like Linux, give up looking after a few steps
		if cur == me {
			return EDEADLK
		}
		next, ok := posixWaits.m[cur]
		if !ok {
			break
		}
		cur = next
	}
	if posixWaits.m == nil {
		posixWaits.m = map[*FDTable]*FDTable{}
	}
	posixWaits.m[me] = owner
	return nil
}

func donePosixWait(me *FDTable) {
	posixWaits.Lock()
	delete(posixWaits.m, me)
	posixWaits.Unlock()
}

// ---- flock ----

func (t *Thread) sysFlock(fd, op int) uint64 {
	f, err := t.getFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if f.Flags()&O_PATH != 0 {
		return errno(EBADF)
	}
	nb := op&LOCK_NB != 0
	var excl bool
	switch op &^ LOCK_NB {
	case LOCK_SH:
	case LOCK_EX:
		excl = true
	case LOCK_UN:
		if l := inodeLocksOf(f.Inode, false); l != nil {
			l.mu.Lock()
			removed := l.removeFlock(f)
			l.mu.Unlock()
			if removed {
				l.q.Notify()
			}
		}
		return 0
	default:
		return errno(EINVAL)
	}
	l := inodeLocksOf(f.Inode, true)
	if l == nil {
		return 0
	}
	ch := make(chan struct{}, 1)
	l.q.Subscribe(ch)
	defer l.q.Unsubscribe(ch)
	l.mu.Lock()
	for _, h := range l.flocks {
		if h.f == f && h.excl == excl {
			l.mu.Unlock()
			return 0
		}
	}
	// Like on Linux, a conversion is not atomic: the old lock goes first, and
	// stays gone if the new one cannot be had.
	if l.removeFlock(f) {
		l.q.Notify()
	}
	for {
		conflict := false
		for _, h := range l.flocks {
			if h.excl || excl {
				conflict = true
				break
			}
		}
		if !conflict {
			l.flocks = append(l.flocks, flockHold{f, excl})
			f.locked.Store(true)
			l.mu.Unlock()
			return 0
		}
		l.mu.Unlock()
		if nb {
			return errno(EAGAIN) // EWOULDBLOCK
		}
		if err := t.Block(ch, -1); err == EINTR {
			return errno(ERESTARTSYS)
		}
		l.mu.Lock()
	}
}

// removeFlock drops the flock lock of f, with l.mu held.
func (l *inodeLocks) removeFlock(f *File) bool {
	for i, h := range l.flocks {
		if h.f == f {
			l.flocks = append(l.flocks[:i], l.flocks[i+1:]...)
			return true
		}
	}
	return false
}

// ---- record locks ----

// lockRange converts l_whence, l_start and l_len to the first and last byte.
func lockRange(f *File, whence int16, start, length int64) (int64, int64, error) {
	var base int64
	switch whence {
	case 0: // SEEK_SET
	case 1: // SEEK_CUR
		f.mu.Lock()
		base = f.Off
		f.mu.Unlock()
	case 2: // SEEK_END
		if f.Inode != nil {
			base = f.Inode.Size()
		} else if st, err := f.Ops.Stat(f); err == nil {
			base = st.Size
		}
	default:
		return 0, 0, EINVAL
	}
	if start > 0 && base > offsetMax-start {
		return 0, 0, EOVERFLOW
	}
	s := base + start
	if s < 0 {
		return 0, 0, EINVAL
	}
	switch {
	case length > 0:
		if length-1 > offsetMax-s {
			return 0, 0, EOVERFLOW
		}
		return s, s + length - 1, nil
	case length < 0:
		e := s - 1
		if s += length; s < 0 {
			return 0, 0, EINVAL
		}
		return s, e, nil
	}
	return s, offsetMax, nil
}

// conflict returns a lock that keeps owner from locking start..end, with
// l.mu held.
func (l *inodeLocks) conflict(owner any, write bool, start, end int64) *rangeLock {
	for i := range l.ranges {
		if l.ranges[i].conflicts(owner, write, start, end) {
			return &l.ranges[i]
		}
	}
	return nil
}

// setRange makes owner's lock on start..end of type typ (F_UNLCK removes
// it), splitting and merging its locks, with l.mu held. It reports whether
// a lock went or got weaker, which may let waiters go on.
func (l *inodeLocks) setRange(owner any, typ int, start, end int64, pid int) bool {
	write := typ == F_WRLCK
	freed := false
	out := l.ranges[:0:0]
	for _, r := range l.ranges {
		if r.owner != owner {
			out = append(out, r)
			continue
		}
		if typ != F_UNLCK && r.write == write && r.start <= plusOne(end) && start <= plusOne(r.end) {
			// The same type, overlapping or adjacent: merge.
			start, end = min(start, r.start), max(end, r.end)
			continue
		}
		if r.end < start || r.start > end {
			out = append(out, r)
			continue
		}
		freed = freed || r.write || typ == F_UNLCK
		if r.start < start {
			left := r
			left.end = start - 1
			out = append(out, left)
		}
		if r.end > end {
			right := r
			right.start = end + 1
			out = append(out, right)
		}
	}
	if typ != F_UNLCK {
		out = append(out, rangeLock{owner: owner, write: write, start: start, end: end, pid: pid})
	}
	// F_GETLK reports the first conflicting lock, as on Linux the one that
	// starts first.
	slices.SortStableFunc(out, func(a, b rangeLock) int { return cmp.Compare(a.start, b.start) })
	l.ranges = out
	return freed
}

func plusOne(v int64) int64 {
	if v == offsetMax {
		return v
	}
	return v + 1
}

// removeOwner drops all record locks of owner, with l.mu held.
func (l *inodeLocks) removeOwner(owner any) bool {
	out := l.ranges[:0]
	for _, r := range l.ranges {
		if r.owner != owner {
			out = append(out, r)
		}
	}
	freed := len(out) != len(l.ranges)
	clear(l.ranges[len(out):])
	l.ranges = out
	return freed
}

// fcntlLock implements F_GETLK, F_SETLK, F_SETLKW and their OFD versions.
func (t *Thread) fcntlLock(fd, cmd int, arg uint64) uint64 {
	f, err := t.getFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if f.Flags()&O_PATH != 0 {
		return errno(EBADF)
	}
	// struct flock is the same on arm64 and x86-64: l_type and l_whence
	// (short), l_start and l_len (off_t, at 8), l_pid (int, at 24); 32 bytes.
	var b [32]byte
	if err := t.P.MM.CopyIn(arg, b[:]); err != nil {
		return errno(EFAULT)
	}
	le := binary.LittleEndian
	typ := int(int16(le.Uint16(b[0:])))
	whence := int16(le.Uint16(b[2:]))
	start, length := int64(le.Uint64(b[8:])), int64(le.Uint64(b[16:]))
	ofd := cmd == F_OFD_GETLK || cmd == F_OFD_SETLK || cmd == F_OFD_SETLKW
	if ofd && le.Uint32(b[24:]) != 0 {
		return errno(EINVAL)
	}
	if cmd == F_GETLK || cmd == F_OFD_GETLK {
		if typ != F_RDLCK && typ != F_WRLCK {
			return errno(EINVAL)
		}
	} else {
		switch typ {
		case F_RDLCK:
			if !f.Readable() {
				return errno(EBADF)
			}
		case F_WRLCK:
			if !f.Writable() {
				return errno(EBADF)
			}
		case F_UNLCK:
		default:
			return errno(EINVAL)
		}
	}
	s, e, err := lockRange(f, whence, start, length)
	if err != nil {
		return errno(err)
	}
	var owner any = t.P.FDs
	if ofd {
		owner = f
	}
	if f.Inode == nil {
		if cmd == F_GETLK || cmd == F_OFD_GETLK {
			le.PutUint16(b[0:], F_UNLCK)
			return errno(t.P.MM.CopyOut(arg, b[:]))
		}
		return 0
	}
	switch cmd {
	case F_GETLK, F_OFD_GETLK:
		le.PutUint16(b[0:], F_UNLCK)
		if l := inodeLocksOf(f.Inode, false); l != nil {
			l.mu.Lock()
			if c := l.conflict(owner, typ == F_WRLCK, s, e); c != nil {
				le.PutUint16(b[0:], F_RDLCK)
				if c.write {
					le.PutUint16(b[0:], F_WRLCK)
				}
				le.PutUint16(b[2:], 0)
				le.PutUint64(b[8:], uint64(c.start))
				var n int64
				if c.end != offsetMax {
					n = c.end - c.start + 1
				}
				le.PutUint64(b[16:], uint64(n))
				pid := int32(c.pid)
				if c.ofd() {
					pid = -1
				}
				le.PutUint32(b[24:], uint32(pid))
			}
			l.mu.Unlock()
		}
		return errno(t.P.MM.CopyOut(arg, b[:]))
	}
	wait := cmd == F_SETLKW || cmd == F_OFD_SETLKW
	if typ == F_UNLCK {
		if l := inodeLocksOf(f.Inode, false); l != nil {
			l.mu.Lock()
			freed := l.setRange(owner, F_UNLCK, s, e, 0)
			l.mu.Unlock()
			if freed {
				l.q.Notify()
			}
		}
		return 0
	}
	l := inodeLocksOf(f.Inode, true)
	var ch chan struct{}
	if wait {
		ch = make(chan struct{}, 1)
		l.q.Subscribe(ch)
		defer l.q.Unsubscribe(ch)
	}
	me, _ := owner.(*FDTable)
	l.mu.Lock()
	for {
		c := l.conflict(owner, typ == F_WRLCK, s, e)
		if c == nil {
			freed := l.setRange(owner, typ, s, e, t.P.PID)
			if me != nil {
				me.locked.Store(true)
			} else {
				f.locked.Store(true)
			}
			l.mu.Unlock()
			if freed {
				l.q.Notify()
			}
			return 0
		}
		if !wait {
			l.mu.Unlock()
			return errno(EAGAIN)
		}
		if other, ok := c.owner.(*FDTable); ok && me != nil {
			if err := waitPosix(me, other); err != nil {
				l.mu.Unlock()
				return errno(err)
			}
		}
		l.mu.Unlock()
		err := t.Block(ch, -1)
		if me != nil {
			donePosixWait(me)
		}
		if err == EINTR {
			return errno(ERESTARTSYS)
		}
		l.mu.Lock()
	}
}

// ---- release ----

// releaseLocks drops the flock and OFD locks of f, whose last reference went.
func (f *File) releaseLocks() {
	if !f.locked.Load() {
		return
	}
	l := inodeLocksOf(f.Inode, false)
	if l == nil {
		return
	}
	l.mu.Lock()
	a := l.removeFlock(f)
	b := l.removeOwner(f)
	l.mu.Unlock()
	if a || b {
		l.q.Notify()
	}
}

// closed drops the POSIX locks of t on the inode of f, which one of t's
// descriptors no longer refers to.
func (t *FDTable) closed(f *File) {
	if !t.locked.Load() {
		return
	}
	l := inodeLocksOf(f.Inode, false)
	if l == nil {
		return
	}
	l.mu.Lock()
	freed := l.removeOwner(t)
	l.mu.Unlock()
	if freed {
		l.q.Notify()
	}
}
