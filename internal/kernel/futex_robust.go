package kernel

import (
	"encoding/binary"

	. "github.com/shibukawa/bacon/internal/linux"
)

// Robust futexes: a thread keeps a list of the locks it holds
// (set_robust_list). When it ends, the kernel marks those it still owns, so
// that the next one to lock learns that their owner died.

const (
	futexOwnerDied  = 0x40000000
	robustListLimit = 2048
)

// releaseRobust goes over the list of the ending thread.
func (t *Thread) releaseRobust() {
	head := t.robust
	if head == 0 {
		return
	}
	t.robust = 0
	var h [24]byte // struct robust_list_head: list.next, futex_offset, list_op_pending
	if t.P.MM.CopyIn(head, h[:]) != nil {
		return
	}
	le := binary.LittleEndian
	entry, off, pending := le.Uint64(h[0:]), le.Uint64(h[8:]), le.Uint64(h[16:])
	for n := 0; entry&^1 != head && n < robustListLimit; n++ {
		// Read the link first: the lock may be freed once it is released.
		var b [8]byte
		ok := t.P.MM.CopyIn(entry&^1, b[:]) == nil
		if entry&^1 != pending&^1 {
			if !t.ownerDied(entry&^1+off, entry&1 != 0, false) {
				return
			}
		}
		if !ok {
			return
		}
		entry = le.Uint64(b[:])
	}
	if pending != 0 {
		t.ownerDied(pending&^1+off, pending&1 != 0, true)
	}
}

// ownerDied marks the futex at addr if t owns it, and wakes a waiter.
func (t *Thread) ownerDied(addr uint64, pi, pending bool) bool {
	if addr&3 != 0 {
		return false
	}
	k := t.P.k
	tid := uint32(t.TID) & futexTIDMask
	old, err := t.P.MM.Update32(addr, func(v uint32) uint32 {
		if v&futexTIDMask != tid {
			return v
		}
		return v&futexWaiters | futexOwnerDied
	})
	if err != nil {
		return false
	}
	switch {
	case old&futexTIDMask == tid:
		if old&futexWaiters == 0 {
			return true
		}
	case pending && !pi && old == 0:
		// Died between releasing the lock and waking a waiter.
	default:
		return true
	}
	if !pi {
		k.futexWake(t.P, addr, 1, futexBitsetMatchAny, false)
		return true
	}
	for _, private := range []bool{false, true} {
		if key, err := k.futexKeyFor(t.P, addr, private); err == nil {
			k.futex.mu.Lock()
			for i, w := range k.futex.waiters {
				if w.key == key && w.bitset == 0 {
					w.woken = true
					close(w.ch)
					k.futex.waiters = append(k.futex.waiters[:i], k.futex.waiters[i+1:]...)
					break
				}
			}
			k.futex.mu.Unlock()
		}
	}
	return true
}

func (t *Thread) sysGetRobustList(pid int, headp, lenp uint64) uint64 {
	o := t
	if pid != 0 {
		if o = t.P.k.Thread(pid); o == nil {
			return errno(ESRCH)
		}
		if !t.mayTrace(o.P) {
			return errno(EPERM)
		}
	}
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], 24)
	if err := t.P.MM.CopyOut(lenp, b[:]); err != nil {
		return errno(EFAULT)
	}
	binary.LittleEndian.PutUint64(b[:], o.robust)
	return errno(t.P.MM.CopyOut(headp, b[:]))
}
