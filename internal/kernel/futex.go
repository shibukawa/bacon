package kernel

import (
	"encoding/binary"
	"slices"
	"sync"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
)

const (
	FUTEX_WAIT           = 0
	FUTEX_WAKE           = 1
	FUTEX_FD             = 2
	FUTEX_REQUEUE        = 3
	FUTEX_CMP_REQUEUE    = 4
	FUTEX_WAKE_OP        = 5
	FUTEX_LOCK_PI        = 6
	FUTEX_UNLOCK_PI      = 7
	FUTEX_TRYLOCK_PI     = 8
	FUTEX_WAIT_BITSET    = 9
	FUTEX_WAKE_BITSET    = 10
	FUTEX_PRIVATE_FLAG   = 128
	FUTEX_CLOCK_REALTIME = 256
	futexBitsetMatchAny  = 0xFFFFFFFF
)

type futexKey struct {
	mm   *mm.AddressSpace // nil for shared (keyed by PA)
	addr uint64
}

type futexWaiter struct {
	key    futexKey
	bitset uint32
	ch     chan struct{}
	woken  bool
}

type futexTable struct {
	mu      sync.Mutex
	waiters []*futexWaiter
}

// forget takes a waiter that was not woken off the list. The caller holds
// ft.mu.
func (ft *futexTable) forget(w *futexWaiter) {
	if i := slices.Index(ft.waiters, w); i >= 0 {
		ft.waiters = slices.Delete(ft.waiters, i, i+1)
	}
}

// futexKeyFor returns the key of a futex. As in Linux, only futexes in
// shared mappings are keyed by their page: private memory is keyed by the
// address space even without FUTEX_PRIVATE_FLAG, because its page changes
// when a copy-on-write fault (after fork) breaks the sharing, which would
// lose the wakeup of a waiter that keyed it before (glibc's pthread_join
// waits on the thread ID without the flag).
func (k *Kernel) futexKeyFor(p *Process, addr uint64, private bool) (futexKey, error) {
	addr = mm.Untag(addr) // the same futex with and without its tag (arm64)
	if private || !p.MM.SharedAt(addr) {
		return futexKey{p.MM, addr}, nil
	}
	pa := p.MM.PhysAddr(addr)
	if pa == 0 {
		return futexKey{}, EFAULT
	}
	return futexKey{nil, pa}, nil
}

func (k *Kernel) futexWake(p *Process, addr uint64, n int, bitset uint32, private bool) int {
	key, err := k.futexKeyFor(p, addr, private)
	if err != nil {
		// Try the private key too: callers that clear_child_tid don't say.
		key = futexKey{p.MM, addr}
	}
	return k.futexWakeKey(key, n, bitset, !private, p, addr)
}

func (k *Kernel) futexWakeKey(key futexKey, n int, bitset uint32, alsoPrivate bool, p *Process, addr uint64) int {
	ft := &k.futex
	ft.mu.Lock()
	defer ft.mu.Unlock()
	woken := 0
	out := ft.waiters[:0]
	for _, w := range ft.waiters {
		match := w.key == key || (alsoPrivate && w.key == futexKey{p.MM, addr})
		if woken < n && match && w.bitset&bitset != 0 {
			w.woken = true
			close(w.ch)
			woken++
			continue
		}
		out = append(out, w)
	}
	for i := len(out); i < len(ft.waiters); i++ {
		ft.waiters[i] = nil
	}
	ft.waiters = out
	return woken
}

func (t *Thread) futexWait(addr uint64, val uint32, bitset uint32, timeout time.Duration, private bool) uint64 {
	k := t.P.k
	if bitset == 0 {
		return errno(EINVAL)
	}
	key, err := k.futexKeyFor(t.P, addr, private)
	if err != nil {
		return errno(err)
	}
	ft := &k.futex
	ft.mu.Lock()
	cur, err := t.P.MM.Load32(addr)
	if err != nil {
		ft.mu.Unlock()
		return errno(EFAULT)
	}
	if cur != val {
		ft.mu.Unlock()
		return errno(EAGAIN)
	}
	w := &futexWaiter{key: key, bitset: bitset, ch: make(chan struct{})}
	ft.waiters = append(ft.waiters, w)
	ft.mu.Unlock()

	dl := t.waitUntil(timeout)
	err = t.Block(w.ch, dl.remaining())
	ft.mu.Lock()
	for err == nil && !w.woken { // spurious wake
		ft.mu.Unlock()
		err = t.Block(w.ch, dl.remaining())
		ft.mu.Lock()
	}
	woken := w.woken
	if !woken {
		ft.forget(w)
	}
	ft.mu.Unlock()
	if woken {
		return 0
	}
	if err == ETIMEDOUT {
		return errno(ETIMEDOUT)
	}
	return errno(ERESTARTSYS)
}

func (t *Thread) sysFutex(uaddr uint64, op int, val uint32, utime, uaddr2 uint64, val3 uint32) uint64 {
	private := op&FUTEX_PRIVATE_FLAG != 0
	cmd := op &^ (FUTEX_PRIVATE_FLAG | FUTEX_CLOCK_REALTIME)
	k := t.P.k
	switch cmd {
	case FUTEX_WAIT, FUTEX_WAIT_BITSET:
		timeout := time.Duration(-1)
		if utime != 0 {
			var b [16]byte
			if err := t.P.MM.CopyIn(utime, b[:]); err != nil {
				return errno(EFAULT)
			}
			d := time.Duration(int64(binary.LittleEndian.Uint64(b[0:])))*time.Second + time.Duration(int64(binary.LittleEndian.Uint64(b[8:])))
			if cmd == FUTEX_WAIT_BITSET {
				// Absolute time.
				now := t.P.k.monoNow()
				if op&FUTEX_CLOCK_REALTIME != 0 {
					now = t.P.k.realNow()
				}
				d -= now
				if d < 0 {
					d = 0
				}
			}
			timeout = d
		}
		bitset := uint32(futexBitsetMatchAny)
		if cmd == FUTEX_WAIT_BITSET {
			bitset = val3
		}
		return t.futexWait(uaddr, val, bitset, timeout, private)
	case FUTEX_WAKE, FUTEX_WAKE_BITSET:
		bitset := uint32(futexBitsetMatchAny)
		if cmd == FUTEX_WAKE_BITSET {
			bitset = val3
			if bitset == 0 {
				return errno(EINVAL)
			}
		}
		return uint64(k.futexWake(t.P, uaddr, int(val), bitset, private))
	case FUTEX_REQUEUE, FUTEX_CMP_REQUEUE:
		if cmd == FUTEX_CMP_REQUEUE {
			cur, err := t.P.MM.Load32(uaddr)
			if err != nil {
				return errno(EFAULT)
			}
			if cur != val3 {
				return errno(EAGAIN)
			}
		}
		key1, err := k.futexKeyFor(t.P, uaddr, private)
		if err != nil {
			return errno(err)
		}
		key2, err := k.futexKeyFor(t.P, uaddr2, private)
		if err != nil {
			return errno(err)
		}
		nreq := int(utime) // val2 is passed in the timeout slot
		ft := &k.futex
		ft.mu.Lock()
		woken, moved := 0, 0
		out := ft.waiters[:0]
		for _, w := range ft.waiters {
			if w.key == key1 {
				if woken < int(val) {
					w.woken = true
					close(w.ch)
					woken++
					continue
				}
				if moved < nreq {
					w.key = key2
					moved++
				}
			}
			out = append(out, w)
		}
		ft.waiters = out
		ft.mu.Unlock()
		return uint64(woken + moved)
	case FUTEX_LOCK_PI, FUTEX_TRYLOCK_PI:
		return t.futexLockPI(uaddr, utime, private, cmd == FUTEX_TRYLOCK_PI)
	case FUTEX_UNLOCK_PI:
		return t.futexUnlockPI(uaddr, private)
	case FUTEX_WAKE_OP:
		opop := (val3 >> 28) & 0xF
		cmp := (val3 >> 24) & 0xF
		oparg := (val3 >> 12) & 0xFFF
		cmparg := val3 & 0xFFF
		if opop&8 != 0 {
			oparg = 1 << (oparg & 31)
			opop &= 7
		}
		if opop > 4 {
			return errno(ENOSYS)
		}
		old, err := t.P.MM.Update32(uaddr2, func(old uint32) uint32 {
			switch opop {
			case 0:
				return oparg
			case 1:
				return old + oparg
			case 2:
				return old | oparg
			case 3:
				return old &^ oparg
			}
			return old ^ oparg
		})
		if err != nil {
			return errno(EFAULT)
		}
		n := k.futexWake(t.P, uaddr, int(val), futexBitsetMatchAny, private)
		so, sc := int32(old), int32(cmparg)
		var ok bool
		switch cmp {
		case 0:
			ok = so == sc
		case 1:
			ok = so != sc
		case 2:
			ok = so < sc
		case 3:
			ok = so <= sc
		case 4:
			ok = so > sc
		case 5:
			ok = so >= sc
		}
		if ok {
			n += k.futexWake(t.P, uaddr2, int(utime), futexBitsetMatchAny, private)
		}
		return uint64(n)
	}
	k.Unsupported("futex op " + itoa(cmd))
	return errno(ENOSYS)
}
