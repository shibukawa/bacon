package kernel

import (
	"sort"
	"time"

	"github.com/shibukawa/bacon/internal/vfs"
)

// File locks on the host. For a file that other containers and programs of
// the host reach too (a bind mount or a volume, see vfs.HostLock), the lock
// table also holds on the host what the container's owners hold together:
// per byte the strongest record lock (POSIX or OFD), and the strongest
// flock lock. Other containers do the same, so their locks meet there, and
// so do those of host programs. A lock that the host refuses is refused as
// if a lock of the container were in the way; a wait for it polls, since the
// host does not say when the other lock goes.

// hostSeg is a range of bytes [start, end) that the host has locked.
type hostSeg struct {
	start, end int64
	typ        vfs.LockType
}

// hostState is what an inode's locks hold on the host.
type hostState struct {
	lock  *vfs.HostLock // nil: the file is the container's alone
	segs  []hostSeg     // sorted, not overlapping, none of LockNone
	flock vfs.LockType
}

// How often a wait for a lock held on the host looks again.
const (
	hostPollMin = time.Millisecond
	hostPollMax = 50 * time.Millisecond
)

// recordUnion returns the strongest record lock per byte of locks.
func recordUnion(locks []fileLock) []hostSeg {
	var bounds []int64
	for _, l := range locks {
		if l.kind != lkFlock {
			bounds = append(bounds, l.start, l.end)
		}
	}
	sort.Slice(bounds, func(i, j int) bool { return bounds[i] < bounds[j] })
	var out []hostSeg
	for i := 0; i+1 < len(bounds); i++ {
		a, b := bounds[i], bounds[i+1]
		if a == b {
			continue
		}
		typ := vfs.LockNone
		for _, l := range locks {
			if l.kind != lkFlock && l.start <= a && b <= l.end {
				typ = max(typ, lockType(l.write))
			}
		}
		if typ == vfs.LockNone {
			continue
		}
		if k := len(out); k > 0 && out[k-1].end == a && out[k-1].typ == typ {
			out[k-1].end = b
			continue
		}
		out = append(out, hostSeg{a, b, typ})
	}
	return out
}

func flockUnion(locks []fileLock) vfs.LockType {
	typ := vfs.LockNone
	for _, l := range locks {
		if l.kind == lkFlock {
			typ = max(typ, lockType(l.write))
		}
	}
	return typ
}

func lockType(write bool) vfs.LockType {
	if write {
		return vfs.LockWrite
	}
	return vfs.LockRead
}

// typeAt is the type of segs at byte off.
func typeAt(segs []hostSeg, off int64) vfs.LockType {
	for _, s := range segs {
		if s.start <= off && off < s.end {
			return s.typ
		}
	}
	return vfs.LockNone
}

// setHost makes the host hold the union of locks. If the host refuses a
// lock (EAGAIN: another process has one in the way), what was changed is
// undone and the host holds what it held before.
func (h *hostState) setHost(locks []fileLock) error {
	if h.lock == nil {
		return nil
	}
	segs, fl := recordUnion(locks), flockUnion(locks)
	if fl != h.flock {
		if err := h.lock.Flock(fl); err != nil {
			return err
		}
	}
	bounds := []int64{}
	for _, s := range append(append([]hostSeg{}, h.segs...), segs...) {
		bounds = append(bounds, s.start, s.end)
	}
	sort.Slice(bounds, func(i, j int) bool { return bounds[i] < bounds[j] })
	type change struct {
		start, end int64
		old        vfs.LockType
	}
	var done []change
	set := func(a, b int64, t vfs.LockType) error {
		end := b - 1 // inclusive for the host
		if b == lockEOF {
			end = lockEOF
		}
		return h.lock.SetRange(a, end, t)
	}
	// Weaker first, so that nothing is held twice in between.
	for pass := 0; pass < 2; pass++ {
		for i := 0; i+1 < len(bounds); i++ {
			a, b := bounds[i], bounds[i+1]
			if a == b {
				continue
			}
			old, now := typeAt(h.segs, a), typeAt(segs, a)
			if old == now || (pass == 0) != (now < old) {
				continue
			}
			if err := set(a, b, now); err != nil {
				for j := len(done) - 1; j >= 0; j-- {
					set(done[j].start, done[j].end, done[j].old)
				}
				if fl != h.flock {
					h.lock.Flock(h.flock)
				}
				return err
			}
			done = append(done, change{a, b, old})
		}
	}
	h.segs, h.flock = segs, fl
	if len(segs) == 0 && fl == vfs.LockNone {
		h.lock.Close() // holds nothing: the descriptor goes
	}
	return nil
}

// hostTest reports a lock of another process on the host that conflicts
// with n.
func hostTest(ino *vfs.Inode, n *fileLock) (fileLock, bool) {
	hl := ino.HostLock()
	if hl == nil || n.kind == lkFlock {
		return fileLock{}, false
	}
	end := n.end - 1
	if n.end == lockEOF {
		end = lockEOF
	}
	c, ok := hl.Test(n.start, end, n.write)
	if !ok {
		return fileLock{}, false
	}
	l := fileLock{kind: lkPOSIX, write: c.Write, start: c.Start, end: lockEOF}
	if c.End != lockEOF {
		l.end = c.End + 1
	}
	return l, true
}

// retakeHost takes the locks of the inodes again on the host, after a
// restore. Those that the host refuses (the container that was checkpointed
// still has them) hold in this container only.
func (lt *lockTable) retakeHost() {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	for _, il := range lt.inodes {
		if il.host.lock != nil {
			il.host.setHost(il.locks)
		}
	}
}

// hostWait is how long a wait for a lock that the host refused sleeps
// before it tries again; it grows with each try.
func hostWait(d time.Duration) time.Duration {
	if d == 0 {
		return hostPollMin
	}
	return min(2*d, hostPollMax)
}
