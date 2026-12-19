package kernel

import (
	"cmp"
	"encoding/binary"
	"math"
	"slices"
	"sync"
	"time"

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
// and its inodes are its own, so this table decides between the container's
// programs. Files without an inode (pipes and sockets made by pipe2 and
// socket) cannot be reached by another open: locking them always succeeds.
//
// Files of bind mounts and volumes can also be used by other containers,
// which are other processes, and by host programs. For those the table is
// mirrored to the host (vfs.HostLock): the host holds, through a descriptor
// of its own, the union of what the container's owners hold, per byte range
// the strongest record lock and the strongest flock lock. A lock is taken on
// the host before the table grants it, so a conflict with another process
// fails with EAGAIN or waits; the host gives up what no owner in the table
// still holds after the table let it go. Waits for the host poll it
// (hostPollMin..hostPollMax), since the host cannot wake the kernel; EDEADLK
// is not found across processes. F_GETLK reports the lock of another process
// with l_pid 0, as Linux does for a process outside the caller's pid
// namespace (even for an OFD lock, which would be -1). When the process ends, the host drops its locks. A
// copy made from a checkpoint (bacon fork) takes the host locks again before
// it runs, and loses those it cannot have, as the original still holds them
// (restore.go).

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

	host      *vfs.HostLock // nil: not a file others can lock
	hostSegs  []hostSeg     // the record locks held on the host
	hostFlock vfs.LockType  // the flock lock held on the host
}

// Polling of a lock another process holds on the host.
const (
	hostPollMin = time.Millisecond
	hostPollMax = 50 * time.Millisecond
)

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
		l = &inodeLocks{host: n.HostLock()}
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
			l.syncFlock(l.flockUnion())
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
		l.syncFlock(l.flockUnion())
		l.q.Notify()
	}
	want := vfs.LockRead
	if excl {
		want = vfs.LockWrite
	}
	poll := hostPollMin
	for {
		conflict := false
		for _, h := range l.flocks {
			if h.excl || excl {
				conflict = true
				break
			}
		}
		timeout := time.Duration(-1)
		if !conflict {
			if l.syncFlock(max(want, l.flockUnion())) == nil {
				l.flocks = append(l.flocks, flockHold{f, excl})
				f.locked.Store(true)
				l.mu.Unlock()
				return 0
			}
			// Another process holds it on the host.
			timeout, poll = poll, min(2*poll, hostPollMax)
		}
		l.mu.Unlock()
		if nb {
			return errno(EAGAIN) // EWOULDBLOCK
		}
		if err := t.Block(ch, timeout); err == EINTR {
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
	out, freed := l.withRange(owner, typ, start, end, pid)
	l.ranges = out
	return freed
}

// withRange returns the record locks as setRange would leave them, without
// changing them.
func (l *inodeLocks) withRange(owner any, typ int, start, end int64, pid int) ([]rangeLock, bool) {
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
	return out, freed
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
		put := func(write bool, start, end int64, pid int32) {
			le.PutUint16(b[0:], F_RDLCK)
			if write {
				le.PutUint16(b[0:], F_WRLCK)
			}
			le.PutUint16(b[2:], 0)
			le.PutUint64(b[8:], uint64(start))
			var n int64
			if end != offsetMax {
				n = end - start + 1
			}
			le.PutUint64(b[16:], uint64(n))
			le.PutUint32(b[24:], uint32(pid))
		}
		// Made if missing: the host is asked through the lock descriptor,
		// which leaves out the container's own locks.
		l := inodeLocksOf(f.Inode, true)
		l.mu.Lock()
		if c := l.conflict(owner, typ == F_WRLCK, s, e); c != nil {
			pid := int32(c.pid)
			if c.ofd() {
				pid = -1
			}
			put(c.write, c.start, c.end, pid)
		} else if l.host != nil {
			if c, ok := l.host.Test(s, e, typ == F_WRLCK); ok {
				// A process outside the container. Other containers lock
				// with OFD locks on the host, whatever their programs use,
				// so the host cannot tell those from POSIX locks.
				put(c.Write, c.Start, c.End, 0)
			}
			l.hostIdle()
		}
		l.mu.Unlock()
		return errno(t.P.MM.CopyOut(arg, b[:]))
	}
	wait := cmd == F_SETLKW || cmd == F_OFD_SETLKW
	if typ == F_UNLCK {
		if l := inodeLocksOf(f.Inode, false); l != nil {
			l.mu.Lock()
			freed := l.setRange(owner, F_UNLCK, s, e, 0)
			l.syncRanges(l.ranges)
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
	poll := hostPollMin
	l.mu.Lock()
	for {
		c := l.conflict(owner, typ == F_WRLCK, s, e)
		if c == nil {
			out, freed := l.withRange(owner, typ, s, e, t.P.PID)
			if l.syncRanges(out) != nil {
				// Another process holds a lock in the way on the host.
				l.mu.Unlock()
				if !wait {
					return errno(EAGAIN)
				}
				timeout := poll
				poll = min(2*poll, hostPollMax)
				if err := t.Block(ch, timeout); err == EINTR {
					return errno(ERESTARTSYS)
				}
				l.mu.Lock()
				continue
			}
			l.ranges = out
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
	if a {
		l.syncFlock(l.flockUnion())
	}
	if b {
		l.syncRanges(l.ranges)
	}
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
	if freed {
		l.syncRanges(l.ranges)
	}
	l.mu.Unlock()
	if freed {
		l.q.Notify()
	}
}

// ---- the host ----

// hostSeg is a byte range locked on the host.
type hostSeg struct {
	start, end int64
	t          vfs.LockType
}

func (r *rangeLock) lockType() vfs.LockType {
	if r.write {
		return vfs.LockWrite
	}
	return vfs.LockRead
}

// bounds returns the sorted starts of the pieces in which every byte has
// the same locks of ranges and segs.
func bounds(ranges []rangeLock, segs ...[]hostSeg) []int64 {
	var pts []int64
	add := func(start, end int64) {
		pts = append(pts, start)
		if end < offsetMax {
			pts = append(pts, end+1)
		}
	}
	for _, r := range ranges {
		add(r.start, r.end)
	}
	for _, ss := range segs {
		for _, g := range ss {
			add(g.start, g.end)
		}
	}
	slices.Sort(pts)
	return slices.Compact(pts)
}

// unionOf returns the strongest lock of ranges at each byte, in order.
func unionOf(ranges []rangeLock) []hostSeg {
	var out []hostSeg
	pts := bounds(ranges)
	for i, p := range pts {
		end := int64(offsetMax)
		if i+1 < len(pts) {
			end = pts[i+1] - 1
		}
		t := vfs.LockNone
		for j := range ranges {
			if ranges[j].start <= p && p <= ranges[j].end {
				t = max(t, ranges[j].lockType())
			}
		}
		if t == vfs.LockNone {
			continue
		}
		if n := len(out); n > 0 && out[n-1].t == t && out[n-1].end+1 == p {
			out[n-1].end = end
			continue
		}
		out = append(out, hostSeg{p, end, t})
	}
	return out
}

func typeAt(segs []hostSeg, p int64) vfs.LockType {
	for _, g := range segs {
		if g.start <= p && p <= g.end {
			return g.t
		}
	}
	return vfs.LockNone
}

// hostOp changes the host lock of start..end from from to to.
type hostOp struct {
	start, end int64
	from, to   vfs.LockType
}

// diffSegs returns the changes that turn the host locks old into new.
func diffSegs(old, new []hostSeg) []hostOp {
	var ops []hostOp
	pts := bounds(nil, old, new)
	for i, p := range pts {
		end := int64(offsetMax)
		if i+1 < len(pts) {
			end = pts[i+1] - 1
		}
		from, to := typeAt(old, p), typeAt(new, p)
		if from == to {
			continue
		}
		if n := len(ops); n > 0 && ops[n-1].from == from && ops[n-1].to == to && ops[n-1].end+1 == p {
			ops[n-1].end = end
			continue
		}
		ops = append(ops, hostOp{p, end, from, to})
	}
	return ops
}

// syncRanges makes the host hold the union of ranges, with l.mu held. If
// another process is in the way it returns EAGAIN, and the host holds what
// it held. Giving locks up cannot fail.
func (l *inodeLocks) syncRanges(ranges []rangeLock) error {
	if l.host == nil {
		return nil
	}
	want := unionOf(ranges)
	ops := diffSegs(l.hostSegs, want)
	// What gets stronger first: a failure leaves all as it was.
	for i, op := range ops {
		if op.to <= op.from {
			continue
		}
		if err := l.host.SetRange(op.start, op.end, op.to); err != nil {
			for _, p := range ops[:i] {
				if p.to > p.from {
					l.host.SetRange(p.start, p.end, p.from)
				}
			}
			l.hostIdle()
			return err
		}
	}
	for _, op := range ops {
		if op.to < op.from {
			l.host.SetRange(op.start, op.end, op.to)
		}
	}
	l.hostSegs = want
	l.hostIdle()
	return nil
}

// flockUnion is the strongest flock lock held, with l.mu held.
func (l *inodeLocks) flockUnion() vfs.LockType {
	t := vfs.LockNone
	for _, h := range l.flocks {
		if h.excl {
			return vfs.LockWrite
		}
		t = vfs.LockRead
	}
	return t
}

// syncFlock makes the host hold the flock lock t, with l.mu held; EAGAIN if
// another process is in the way. sysFlock only goes from none to a lock, or
// from a lock to none or a weaker one: on Linux, flock(2) gives up the old
// lock before it tries for a stronger one, and would lose it on a failure.
func (l *inodeLocks) syncFlock(t vfs.LockType) error {
	if l.host == nil || t == l.hostFlock {
		return nil
	}
	if err := l.host.Flock(t); err != nil {
		l.hostIdle()
		return err
	}
	l.hostFlock = t
	l.hostIdle()
	return nil
}

// hostIdle closes the lock descriptor when the host holds nothing.
func (l *inodeLocks) hostIdle() {
	if l.host != nil && len(l.hostSegs) == 0 && l.hostFlock == vfs.LockNone {
		l.host.Close()
	}
}

// retake takes the host locks of a restored table again, with l.mu held.
// What another process holds now, such as the original of a copy, is lost:
// the copy's programs no longer have those locks.
func (l *inodeLocks) retake() {
	if l.host == nil {
		return
	}
	if l.syncRanges(l.ranges) != nil {
		l.ranges = nil
	}
	if l.syncFlock(l.flockUnion()) != nil {
		l.flocks = nil
	}
}
