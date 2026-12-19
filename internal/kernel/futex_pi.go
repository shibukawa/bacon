package kernel

import (
	"encoding/binary"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// Priority-inheritance futexes (FUTEX_LOCK_PI and so on), which C libraries
// use for PTHREAD_PRIO_INHERIT mutexes; musl checks for them when such a
// mutex is set up. The word holds the TID of the owner and FUTEX_WAITERS
// while threads wait in the kernel. Guest threads have no priorities to
// raise here, so these are plain locks. A robust one whose owner dies (see
// futex_robust.go) goes to a waiter with FUTEX_OWNER_DIED kept in the word.

const (
	futexWaiters = 0x80000000
	futexTIDMask = 0x3fffffff
)

// piWaiters reports whether threads wait for the lock at key. Called with
// the table's lock held. Waiters of PI locks have a zero bitset, so that
// FUTEX_WAKE does not match them.
func (ft *futexTable) piWaiters(key futexKey) (n int) {
	for _, w := range ft.waiters {
		if w.key == key && w.bitset == 0 {
			n++
		}
	}
	return n
}

// wakePI wakes one waiter for the PI lock at key and returns how many
// waited. Called with the table's lock held.
func (ft *futexTable) wakePI(key futexKey) int {
	n := ft.piWaiters(key)
	for i, w := range ft.waiters {
		if w.key == key && w.bitset == 0 {
			w.woken = true
			close(w.ch)
			ft.waiters = append(ft.waiters[:i], ft.waiters[i+1:]...)
			break
		}
	}
	return n
}

// futexLockPI takes the lock at addr, waiting until timeout (absolute, on
// CLOCK_REALTIME) unless try is set.
func (t *Thread) futexLockPI(addr uint64, utime uint64, private, try bool) uint64 {
	k := t.P.k
	key, err := k.futexKeyFor(t.P, addr, private)
	if err != nil {
		return errno(err)
	}
	timeout := time.Duration(-1)
	if utime != 0 && !try {
		var b [16]byte
		if err := t.P.MM.CopyIn(utime, b[:]); err != nil {
			return errno(EFAULT)
		}
		at := time.Duration(int64(binary.LittleEndian.Uint64(b[0:])))*time.Second + time.Duration(int64(binary.LittleEndian.Uint64(b[8:])))
		timeout = max(at-k.realNow(), 0)
	}
	dl := deadlineFrom(timeout)
	tid := uint32(t.TID) & futexTIDMask
	ft := &k.futex
	for {
		ft.mu.Lock()
		others := ft.piWaiters(key) > 0
		old, err := t.P.MM.Update32(addr, func(v uint32) uint32 {
			switch {
			case v&futexTIDMask == 0 && others:
				return tid | futexWaiters | v&futexOwnerDied
			case v&futexTIDMask == 0:
				return tid | v&futexOwnerDied
			case v&futexTIDMask == tid || try:
				return v
			}
			return v | futexWaiters
		})
		switch {
		case err != nil:
			ft.mu.Unlock()
			return errno(EFAULT)
		case old&futexTIDMask == 0:
			ft.mu.Unlock()
			return 0
		case old&futexTIDMask == tid:
			ft.mu.Unlock()
			return errno(EDEADLK)
		case try:
			ft.mu.Unlock()
			return errno(EAGAIN)
		}
		w := &futexWaiter{key: key, ch: make(chan struct{})}
		ft.waiters = append(ft.waiters, w)
		ft.mu.Unlock()

		err = t.Block(w.ch, dl.remaining())
		ft.mu.Lock()
		woken := w.woken
		if !woken {
			ft.forget(w)
		}
		ft.mu.Unlock()
		switch {
		case woken || err == nil:
			// The lock was released (or this was spurious): try again.
		case err == ETIMEDOUT:
			return errno(ETIMEDOUT)
		default:
			return errno(ERESTARTNOINTR)
		}
	}
}

// futexUnlockPI releases the lock at addr and wakes one waiter, which then
// takes it like any other thread. While more wait, the word keeps
// FUTEX_WAITERS, so that the next owner unlocks through the kernel too.
func (t *Thread) futexUnlockPI(addr uint64, private bool) uint64 {
	k := t.P.k
	key, err := k.futexKeyFor(t.P, addr, private)
	if err != nil {
		return errno(err)
	}
	tid := uint32(t.TID) & futexTIDMask
	ft := &k.futex
	ft.mu.Lock()
	defer ft.mu.Unlock()
	cur, err := t.P.MM.Load32(addr)
	if err != nil {
		return errno(EFAULT)
	}
	if cur&futexTIDMask != tid {
		return errno(EPERM)
	}
	var next uint32
	if n := ft.wakePI(key); n > 1 {
		next = futexWaiters
	}
	if _, err := t.P.MM.Update32(addr, func(uint32) uint32 { return next }); err != nil {
		return errno(EFAULT)
	}
	return 0
}
