package kernel

import (
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// File locks, as on Linux: POSIX record locks (F_SETLK), open file
// description locks (F_OFD_SETLK) and flock. They are advisory and belong to
// the container; for files of bind mounts and volumes the host holds them
// too, so that other containers and programs of the host meet them
// (hostlocks.go).
//
//   - A POSIX lock belongs to the descriptor table (Linux: the files_struct),
//     so threads share it and a forked child does not inherit it. Closing any
//     descriptor of the file releases all the table's locks on the file.
//   - An OFD lock belongs to the open file description, and goes with its
//     last descriptor. It conflicts with POSIX locks.
//   - A flock lock belongs to the open file description too, covers the whole
//     file, and is independent of the other two.

type lockKind uint8

const (
	lkPOSIX lockKind = iota + 1 // owner *FDTable
	lkOFD                       // owner *File
	lkFlock                     // owner *File
)

// lockEOF is the end of a lock that extends to the end of the file and
// beyond.
const lockEOF = math.MaxInt64

type fileLock struct {
	kind       lockKind
	owner      any
	write      bool
	start, end int64 // [start, end)
	pid        int   // of the process that set it, for F_GETLK and /proc/locks
}

func (a *fileLock) conflicts(b *fileLock) bool {
	if (a.kind == lkFlock) != (b.kind == lkFlock) || a.owner == b.owner || !a.write && !b.write {
		return false
	}
	return a.start < b.end && b.start < a.end
}

// inodeLocks are the locks of one file.
type inodeLocks struct {
	ino   uint64 // for /proc/locks
	dev   uint64
	locks []fileLock
	wake  chan struct{} // closed when a lock goes or becomes weaker
	host  hostState
}

// conflict returns the lock that conflicts with n and starts first: Linux
// keeps the locks of an owner sorted, and F_GETLK reports the first.
func (il *inodeLocks) conflict(n *fileLock) *fileLock {
	var c *fileLock
	for i := range il.locks {
		if l := &il.locks[i]; l.conflicts(n) && (c == nil || l.start < c.start) {
			c = l
		}
	}
	return c
}

// release wakes the threads that wait for the file.
func (il *inodeLocks) release() {
	if il.wake != nil {
		close(il.wake)
		il.wake = nil
	}
}

// waitChan returns the channel that release closes.
func (il *inodeLocks) waitChan() chan struct{} {
	if il.wake == nil {
		il.wake = make(chan struct{})
	}
	return il.wake
}

// apply sets (or with unlock removes) n's range for n's owner: locks of the
// owner in the range are cut out, and one of the same type next to it or
// overlapping is merged with it. It reports whether a lock went or became
// weaker, which may let others go ahead.
func (il *inodeLocks) apply(n fileLock, unlock bool) (weaker bool) {
	il.locks, weaker = il.applied(n, unlock)
	return weaker
}

// applied returns the locks that apply would leave, without changing il.
func (il *inodeLocks) applied(n fileLock, unlock bool) (out []fileLock, weaker bool) {
	out = make([]fileLock, 0, len(il.locks)+2)
	var cut []fileLock
	for _, l := range il.locks {
		switch {
		case l.kind != n.kind || l.owner != n.owner:
			out = append(out, l)
		case !unlock && l.write == n.write && l.start <= n.end && n.start <= l.end:
			// Same type, overlapping or adjacent: one lock.
			n.start, n.end = min(n.start, l.start), max(n.end, l.end)
		case l.end <= n.start || n.end <= l.start:
			out = append(out, l)
		default:
			// The part of l inside n goes; what is left of it stays.
			weaker = weaker || unlock || l.write && !n.write
			if l.start < n.start {
				left := l
				left.end = n.start
				cut = append(cut, left)
			}
			if n.end < l.end {
				right := l
				right.start = n.end
				cut = append(cut, right)
			}
		}
	}
	out = append(out, cut...)
	if !unlock {
		out = append(out, n)
	}
	return out, weaker
}

// lockTable holds the file locks of a kernel.
type lockTable struct {
	mu     sync.Mutex
	inodes map[*vfs.Inode]*inodeLocks
	// waits records which POSIX owner each waiting POSIX owner waits for,
	// to refuse a wait that would never end (EDEADLK).
	waits map[*FDTable]*FDTable
	posix atomic.Int32 // POSIX locks held, so that close need not look
}

func (lt *lockTable) get(n *vfs.Inode) *inodeLocks {
	if lt.inodes == nil {
		lt.inodes = map[*vfs.Inode]*inodeLocks{}
	}
	il := lt.inodes[n]
	if il == nil {
		st := inodeStat(n)
		il = &inodeLocks{ino: st.Ino, dev: st.Dev, host: hostState{lock: n.HostLock()}}
		lt.inodes[n] = il
	}
	return il
}

// tidy forgets a file without locks, once nobody waits for it.
func (lt *lockTable) tidy(n *vfs.Inode, il *inodeLocks) {
	if len(il.locks) == 0 && il.wake == nil {
		delete(lt.inodes, n)
	}
}

// countPOSIX recounts the POSIX locks after a change of il.
func (lt *lockTable) countPOSIX(before int, il *inodeLocks) {
	lt.posix.Add(int32(posixCount(il) - before))
}

func posixCount(il *inodeLocks) int {
	n := 0
	for i := range il.locks {
		if il.locks[i].kind == lkPOSIX {
			n++
		}
	}
	return n
}

// remove drops the locks for which drop is true.
func (lt *lockTable) remove(n *vfs.Inode, drop func(*fileLock) bool) {
	il := lt.inodes[n]
	if il == nil {
		return
	}
	before := posixCount(il)
	out := il.locks[:0]
	gone := false
	for _, l := range il.locks {
		if drop(&l) {
			gone = true
			continue
		}
		out = append(out, l)
	}
	il.locks = out
	if gone {
		il.host.setHost(il.locks) // only less: the host cannot refuse
		lt.countPOSIX(before, il)
		il.release()
	}
	lt.tidy(n, il)
}

// closed is called when descriptor table t closes a descriptor of f: the
// table's POSIX locks on the file go.
func (lt *lockTable) closed(t *FDTable, f *File) {
	if lt == nil || f.lockInode() == nil || lt.posix.Load() == 0 {
		return
	}
	lt.mu.Lock()
	lt.remove(f.lockInode(), func(l *fileLock) bool { return l.kind == lkPOSIX && l.owner == t })
	lt.mu.Unlock()
}

// fileReleased is called when the last descriptor of f is gone: its OFD and
// flock locks go.
func (lt *lockTable) fileReleased(f *File) {
	if f.lockInode() == nil {
		return
	}
	lt.mu.Lock()
	lt.remove(f.lockInode(), func(l *fileLock) bool { return l.kind != lkPOSIX && l.owner == f })
	lt.mu.Unlock()
}

// lockInode is the inode that locks of f are on: its own, or the one that
// the anonymous files of its kind share (File.anon); nil for none.
func (f *File) lockInode() *vfs.Inode {
	if f.Inode != nil {
		return f.Inode
	}
	return f.anon
}

// deadlock reports whether owner waiting for blocker would wait forever.
func (lt *lockTable) deadlock(owner, blocker *FDTable) bool {
	for i := 0; blocker != nil && i < 1000; i++ {
		if blocker == owner {
			return true
		}
		blocker = lt.waits[blocker]
	}
	return false
}

// lock sets n (or removes its range, with unlock). With wait it waits for
// conflicting locks to go; else it fails with EAGAIN.
func (t *Thread) lock(f *File, n fileLock, unlock, wait bool) error {
	lt := &t.P.k.locks
	if n.kind != lkPOSIX {
		f.locks.Store(lt)
	}
	ino := f.lockInode()
	first := true
	var poll time.Duration // waiting for a lock of the host
	for {
		lt.mu.Lock()
		il := lt.get(ino)
		before := posixCount(il)
		if n.kind == lkFlock && first {
			// Converting a flock lock is not atomic: the old one goes
			// first, as on Linux.
			lt.remove(ino, func(l *fileLock) bool { return l.kind == lkFlock && l.owner == f })
			il = lt.get(ino)
			before = posixCount(il)
			if unlock {
				lt.mu.Unlock()
				return nil
			}
		}
		first = false
		var c *fileLock
		if !unlock {
			c = il.conflict(&n)
		}
		var hostErr error
		if c == nil {
			var locks []fileLock
			weaker := false
			if n.kind == lkFlock {
				locks = append(append(locks, il.locks...), n)
			} else {
				locks, weaker = il.applied(n, unlock)
			}
			if hostErr = il.host.setHost(locks); hostErr == nil {
				il.locks = locks
				if weaker {
					il.release()
				}
				lt.countPOSIX(before, il)
				lt.tidy(ino, il)
				lt.mu.Unlock()
				return nil
			}
		}
		if !wait {
			lt.tidy(ino, il)
			lt.mu.Unlock()
			return EAGAIN
		}
		if hostErr != nil {
			// Held by another container or a program of the host: look
			// again a little later, or when a lock here goes.
			ch := il.waitChan()
			lt.mu.Unlock()
			poll = hostWait(poll)
			if err := t.Block(ch, poll); err == EINTR {
				return ERESTARTSYS
			}
			continue
		}
		var me *FDTable
		if n.kind == lkPOSIX {
			me = n.owner.(*FDTable)
			if b, ok := c.owner.(*FDTable); ok && c.kind == lkPOSIX {
				if lt.deadlock(me, b) {
					lt.mu.Unlock()
					return EDEADLK
				}
				if lt.waits == nil {
					lt.waits = map[*FDTable]*FDTable{}
				}
				lt.waits[me] = b
			}
		}
		ch := il.waitChan()
		lt.mu.Unlock()
		err := t.Block(ch, -1)
		if me != nil {
			lt.mu.Lock()
			delete(lt.waits, me)
			lt.mu.Unlock()
		}
		if err == EINTR {
			return ERESTARTSYS
		}
	}
}

// struct flock, the same on x86-64 and arm64: l_type (16 bits), l_whence
// (16), l_start (64), l_len (64), l_pid (32).
const flockSize = 32

// l_whence.
const (
	seekSet = 0
	seekCur = 1
	seekEnd = 2
)

const (
	F_RDLCK = 0
	F_WRLCK = 1
	F_UNLCK = 2
)

// lockRange reads the range of a struct flock.
func (t *Thread) lockRange(f *File, b []byte) (start, end int64, err error) {
	le := binary.LittleEndian
	whence, off, n := int16(le.Uint16(b[2:])), int64(le.Uint64(b[8:])), int64(le.Uint64(b[16:]))
	var base int64
	switch whence {
	case seekSet:
	case seekCur:
		f.mu.Lock()
		base = f.Off
		f.mu.Unlock()
	case seekEnd:
		if f.Inode != nil {
			base = f.Inode.Size()
		}
	default:
		return 0, 0, EINVAL
	}
	start = base + off
	switch {
	case n > 0:
		if start > math.MaxInt64-n {
			return 0, 0, EOVERFLOW
		}
		end = start + n
	case n == 0:
		end = lockEOF
	default:
		start, end = start+n, start
	}
	if start < 0 {
		return 0, 0, EINVAL
	}
	return start, end, nil
}

// sysFcntlLock is fcntl's F_GETLK, F_SETLK, F_SETLKW and their OFD forms.
func (t *Thread) sysFcntlLock(fd, cmd int, arg uint64) uint64 {
	f, err := t.getFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	b := make([]byte, flockSize)
	if err := t.P.MM.CopyIn(arg, b); err != nil {
		return errno(EFAULT)
	}
	le := binary.LittleEndian
	typ := le.Uint16(b[0:])
	ofd := cmd == F_OFD_GETLK || cmd == F_OFD_SETLK || cmd == F_OFD_SETLKW
	if ofd && le.Uint32(b[24:]) != 0 {
		return errno(EINVAL) // l_pid must be 0
	}
	if typ > F_UNLCK || typ == F_UNLCK && (cmd == F_GETLK || cmd == F_OFD_GETLK) {
		return errno(EINVAL)
	}
	if f.lockInode() == nil {
		// Nothing to lock (an anonymous file): nobody else can.
		if cmd == F_GETLK || cmd == F_OFD_GETLK {
			le.PutUint16(b[0:], F_UNLCK)
			return errno(t.P.MM.CopyOut(arg, b))
		}
		return 0
	}
	start, end, err := t.lockRange(f, b)
	if err != nil {
		return errno(err)
	}
	n := fileLock{kind: lkPOSIX, owner: any(t.FDs()), write: typ == F_WRLCK, start: start, end: end, pid: t.P.PID}
	if ofd {
		n.kind, n.owner, n.pid = lkOFD, f, -1
	}
	switch cmd {
	case F_GETLK, F_OFD_GETLK:
		lt := &t.P.k.locks
		lt.mu.Lock()
		var c fileLock
		found := false
		if il := lt.inodes[f.lockInode()]; il != nil {
			if p := il.conflict(&n); p != nil {
				c, found = *p, true
			}
		}
		lt.mu.Unlock()
		if !found {
			c, found = hostTest(f.lockInode(), &n) // l_pid 0: not one of the container
		}
		if !found {
			le.PutUint16(b[0:], F_UNLCK)
		} else {
			typ := uint16(F_RDLCK)
			if c.write {
				typ = F_WRLCK
			}
			le.PutUint16(b[0:], typ)
			le.PutUint16(b[2:], seekSet)
			le.PutUint64(b[8:], uint64(c.start))
			var n int64
			if c.end != lockEOF {
				n = c.end - c.start
			}
			le.PutUint64(b[16:], uint64(n))
			le.PutUint32(b[24:], uint32(int32(c.pid)))
		}
		return errno(t.P.MM.CopyOut(arg, b))
	}
	unlock := typ == F_UNLCK
	if !unlock && (n.write && !f.Writable() || !n.write && !f.Readable()) {
		return errno(EBADF)
	}
	return errno(t.lock(f, n, unlock, cmd == F_SETLKW || cmd == F_OFD_SETLKW))
}

// flock(2) operations.
const (
	LOCK_SH = 1
	LOCK_EX = 2
	LOCK_NB = 4
	LOCK_UN = 8
)

func (t *Thread) sysFlock(fd int, op int) uint64 {
	f, err := t.getIOFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	var unlock, write bool
	switch op &^ LOCK_NB {
	case LOCK_SH:
	case LOCK_EX:
		write = true
	case LOCK_UN:
		unlock = true
	default:
		return errno(EINVAL)
	}
	if f.lockInode() == nil {
		return 0
	}
	n := fileLock{kind: lkFlock, owner: f, write: write, start: 0, end: lockEOF, pid: t.P.PID}
	return errno(t.lock(f, n, unlock, op&LOCK_NB == 0))
}

// procLocks is /proc/locks.
func (k *Kernel) procLocks() string {
	lt := &k.locks
	lt.mu.Lock()
	type line struct {
		l   fileLock
		il  *inodeLocks
		seq int
	}
	var all []line
	for _, il := range lt.inodes {
		for _, l := range il.locks {
			all = append(all, line{l, il, len(all)})
		}
	}
	lt.mu.Unlock()
	sort.Slice(all, func(i, j int) bool {
		if all[i].il.ino != all[j].il.ino {
			return all[i].il.ino < all[j].il.ino
		}
		return all[i].l.start < all[j].l.start
	})
	var sb strings.Builder
	for i, x := range all {
		kind := map[lockKind]string{lkPOSIX: "POSIX ", lkOFD: "OFDLCK", lkFlock: "FLOCK "}[x.l.kind]
		typ := "READ "
		if x.l.write {
			typ = "WRITE"
		}
		end := "EOF"
		if x.l.end != lockEOF {
			end = fmt.Sprint(x.l.end - 1)
		}
		dev := x.il.dev
		fmt.Fprintf(&sb, "%d: %s ADVISORY  %s %d %02x:%02x:%d %d %s\n",
			i+1, kind, typ, x.l.pid, dev>>8&0xFFF, dev&0xFF|dev>>12&0xFFF00, x.il.ino, x.l.start, end)
	}
	return sb.String()
}
