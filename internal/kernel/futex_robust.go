package kernel

import (
	"encoding/binary"

	. "github.com/shibukawa/bacon/internal/linux"
)

// Robust futexes (set_robust_list(2)): a thread keeps a list of the locks it
// holds in its own memory, and the kernel walks it when the thread exits or
// executes a program. A lock whose word still names the thread gets
// FUTEX_OWNER_DIED, and one waiter is woken, so that it takes the lock and
// learns that the owner died (EOWNERDEAD of pthread_mutex_lock).
//
// struct robust_list_head { next *robust_list; futex_offset long;
// list_op_pending *robust_list }. Bit 0 of a list pointer marks a PI lock.

const (
	futexOwnerDied   = 0x40000000
	robustHeadSize   = 24
	robustListLimit  = 2048 // ROBUST_LIST_LIMIT: a list that loops ends here
	robustEntryPIBit = 1
)

func (t *Thread) sysSetRobustList(head, size uint64) uint64 {
	if size != robustHeadSize {
		return errno(EINVAL)
	}
	t.robust = head
	return 0
}

func (t *Thread) sysGetRobustList(tid int, headp, sizep uint64) uint64 {
	o := t
	if tid != 0 {
		if o = t.P.k.Thread(tid); o == nil {
			return errno(ESRCH)
		}
		if o.P != t.P {
			me, them := t.P.creds(), o.P.creds()
			if !me.mayInspect(&them) {
				return errno(EPERM)
			}
		}
	}
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], o.robust)
	if err := t.P.MM.CopyOut(headp, b[:]); err != nil {
		return errno(EFAULT)
	}
	binary.LittleEndian.PutUint64(b[:], robustHeadSize)
	return errno(t.P.MM.CopyOut(sizep, b[:]))
}

// exitRobustList releases the robust locks of the thread, which exits or
// executes a program. Faults end the walk, as in Linux.
func (t *Thread) exitRobustList() {
	head := t.robust
	t.robust = 0
	if head == 0 {
		return
	}
	as := t.P.MM
	if as == nil {
		return
	}
	read := func(a uint64) (uint64, bool) {
		var b [8]byte
		if as.CopyIn(a, b[:]) != nil {
			return 0, false
		}
		return binary.LittleEndian.Uint64(b[:]), true
	}
	entry, ok1 := read(head)
	off, ok2 := read(head + 8)
	pending, ok3 := read(head + 16)
	if !ok1 || !ok2 || !ok3 {
		return
	}
	for i := 0; entry != head && entry != 0 && i < robustListLimit; i++ {
		next, ok := read(entry &^ robustEntryPIBit)
		// The one in list_op_pending is done below.
		if entry != pending {
			t.futexDied((entry&^robustEntryPIBit)+off, entry&robustEntryPIBit != 0, false)
		}
		if !ok {
			return
		}
		entry = next
	}
	if pending != 0 {
		t.futexDied((pending&^robustEntryPIBit)+off, pending&robustEntryPIBit != 0, true)
	}
}

// futexDied is handle_futex_death: the lock at addr, which the thread was
// taking or releasing if pending, loses its owner.
func (t *Thread) futexDied(addr uint64, pi, pending bool) {
	if addr&3 != 0 {
		return
	}
	p, k := t.P, t.P.k
	tid := uint32(t.TID) & futexTIDMask
	ft := &k.futex
	ft.mu.Lock()
	var ours bool
	old, err := p.MM.Update32(addr, func(v uint32) uint32 {
		if ours = v&futexTIDMask == tid; ours {
			return v&futexWaiters | futexOwnerDied
		}
		return v
	})
	ft.mu.Unlock()
	switch {
	case err != nil:
	case pending && !pi && old == 0:
		// It died between releasing the lock and waking a waiter, or while
		// it was taking a lock that a waiter may have been woken for.
		k.futexWake(p, addr, 1, ^uint32(0), false)
	case !ours:
	case pi:
		// PI locks have no state of their own here (futex_pi.go): their
		// waiters retry, and the first takes it with FUTEX_OWNER_DIED.
		if key, err := k.futexKeyFor(p, addr, false); err == nil {
			ft.mu.Lock()
			ft.wakePI(key)
			ft.mu.Unlock()
		}
	case old&futexWaiters != 0:
		k.futexWake(p, addr, 1, ^uint32(0), false)
	}
}
