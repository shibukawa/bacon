package vfs

import (
	"math"
	"sync"
)

// Host file locks. The kernel keeps the locks of a container's programs
// (package kernel, locks.go and hostlocks.go); for a file that other containers and host
// programs can reach too (a bind mount or a volume: a HostData that is not
// private), it also holds the same locks on the host, through a HostLock.
//
// A HostLock is one descriptor (a handle on Windows) of the host file, opened
// for nothing but locking. The kernel sets on it the union of what all the
// container's lock owners hold: per byte range the strongest record lock, and
// the strongest flock lock. Other containers are other processes, so that
// keeps them out the way the host keeps out any program.
//
//   - Linux: record locks are open file description (OFD) locks (F_OFD_SETLK,
//     Linux 3.15). They belong to the lock descriptor alone: closing other
//     descriptors of the file, which HostData does all the time, leaves them
//     (classic POSIX locks would go with any close of the file in the
//     process). flock locks are flock(2) on the same descriptor; as on Linux
//     in general, they and record locks are separate.
//   - macOS: has OFD locks too, the same way, though its headers do not
//     declare them (F_OFD_SETLK is 90). There flock(2) and record locks are
//     one kind: a flock lock is a lock of the whole file. So that a guest's
//     flock lock does not collide with the record locks of the same
//     container, a flock lock is a record lock of the last byte (offset
//     math.MaxInt64) and record locks stop before it. A host program's flock
//     still meets both, as it would meet any lock on macOS.
//   - Windows: LockFileEx. Its locks are mandatory: a locked range cannot be
//     read or written through other handles, bacon's own data handle
//     included. So the locks are taken where no data can be, beyond 2^63:
//     a record lock of bytes s..e is the range 2^63+s..2^63+e, a flock lock
//     the byte 2^63-1. Containers see each other's locks, Windows programs do
//     not see them (nor do containers see theirs). Untested.
//
// Locks are taken without waiting; the kernel waits by trying again. A host
// that cannot lock (an old Linux without OFD locks, a file system without
// locks, a file that cannot be opened) leaves the locks to the kernel, as
// before: they hold within the container only.
//
// Hard links: every name of a host file has an inode of its own (LinkHost),
// so locks set through two names of one file in the same container meet on
// the host.

// LockType is the type of a host lock.
type LockType int8

const (
	LockNone LockType = iota
	LockRead
	LockWrite
)

// HostConflict describes a lock that keeps a HostLock from locking.
type HostConflict struct {
	Write      bool
	Start, End int64 // the bytes, End inclusive (math.MaxInt64: to the end)
}

// HostLock locks a host file on the host; see above. The methods are
// serialized by the caller (the kernel's lock table of the inode).
type HostLock struct {
	h   *HostData
	mu  sync.Mutex
	sys hostLockSys
}

const lockMax = math.MaxInt64

// HostLock returns the host lock of the file of n, nil if n is not a host
// file that others can use.
func (n *Inode) HostLock() *HostLock {
	h, ok := n.Contents().(*HostData)
	if !ok || h.private {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lock == nil {
		h.lock = &HostLock{h: h}
	}
	return h.lock
}

// path returns the host path to open, "" if the file has none.
func (l *HostLock) path() string {
	l.h.mu.RLock()
	defer l.h.mu.RUnlock()
	if l.h.unlinked {
		return ""
	}
	return l.h.Path
}

// SetRange makes the record lock of bytes start..end (inclusive) of type t,
// LockNone unlocking them, like F_SETLK. It returns EAGAIN if another process
// has a conflicting lock; other failures leave the host alone.
func (l *HostLock) SetRange(start, end int64, t LockType) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sys.setRange(l, start, end, t)
}

// Flock makes the flock lock of type t, like flock(2) with LOCK_NB.
func (l *HostLock) Flock(t LockType) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sys.flock(l, t)
}

// Test reports a lock of another process that conflicts with a record lock
// of start..end, like F_GETLK.
func (l *HostLock) Test(start, end int64, write bool) (HostConflict, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sys.test(l, start, end, write)
}

// Close drops all locks: the caller holds none any more.
func (l *HostLock) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sys.close()
}
