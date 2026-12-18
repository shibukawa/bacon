package a64

import (
	"sync"
	"sync/atomic"
	"unsafe"
)

// Atomic accesses to guest memory. The callers have checked alignment, so
// an access never crosses a page. Bytes and halfwords are done on the
// aligned word that holds them.

var fenceWord atomic.Uint32

// fence orders memory accesses (DMB, DSB, acquire/release of sizes that
// have no atomic load or store). An atomic read-modify-write is a full
// barrier on the hosts Go supports.
func fence() { fenceWord.Add(1) }

func (c *CPU) ptr(addr uint64, perm Perm) (unsafe.Pointer, bool) {
	return c.translate(addr, perm)
}

// word returns the aligned 32-bit word holding a byte or halfword at addr,
// and the bit position of the value in it.
func word(p unsafe.Pointer, addr uint64) (*uint32, uint32) {
	off := addr & 3
	return (*uint32)(unsafe.Add(p, -int(off))), uint32(off * 8)
}

func (c *CPU) loadAtomic(addr uint64, bytes int) (uint64, bool) {
	p, ok := c.ptr(addr, PermRead)
	if !ok {
		return 0, false
	}
	switch bytes {
	case 8:
		return atomic.LoadUint64((*uint64)(p)), true
	case 4:
		return uint64(atomic.LoadUint32((*uint32)(p))), true
	default:
		w, sh := word(p, addr)
		return uint64(atomic.LoadUint32(w)>>sh) & ones(uint32(bytes*8)), true
	}
}

func (c *CPU) storeAtomic(addr uint64, bytes int, v uint64) bool {
	p, ok := c.ptr(addr, PermWrite)
	if !ok {
		return false
	}
	switch bytes {
	case 8:
		atomic.StoreUint64((*uint64)(p), v)
	case 4:
		atomic.StoreUint32((*uint32)(p), uint32(v))
	default:
		c.rmwPtr(p, addr, bytes, func(uint64) uint64 { return v })
	}
	return true
}

// casValue compares the value at addr with old and, if equal, replaces it
// with nw. It returns the value found.
func (c *CPU) casValue(addr uint64, bytes int, old, nw uint64) uint64 {
	p, _ := c.ptr(addr, PermWrite)
	m := ones(uint32(bytes * 8))
	old, nw = old&m, nw&m
	switch bytes {
	case 8:
		for {
			cur := atomic.LoadUint64((*uint64)(p))
			if cur != old || atomic.CompareAndSwapUint64((*uint64)(p), cur, nw) {
				return cur
			}
		}
	case 4:
		for {
			cur := uint64(atomic.LoadUint32((*uint32)(p)))
			if cur != old || atomic.CompareAndSwapUint32((*uint32)(p), uint32(cur), uint32(nw)) {
				return cur
			}
		}
	default:
		w, sh := word(p, addr)
		for {
			cw := atomic.LoadUint32(w)
			cur := uint64(cw>>sh) & m
			if cur != old {
				return cur
			}
			nwWord := cw&^(uint32(m)<<sh) | uint32(nw)<<sh
			if atomic.CompareAndSwapUint32(w, cw, nwWord) {
				return cur
			}
		}
	}
}

// cas reports whether the value at addr was old and is now nw.
func (c *CPU) cas(addr uint64, bytes int, old, nw uint64) bool {
	m := ones(uint32(bytes * 8))
	return c.casValue(addr, bytes, old, nw) == old&m
}

// rmw applies op to the value at addr atomically and returns the old value.
func (c *CPU) rmw(addr uint64, bytes int, op func(uint64) uint64) uint64 {
	p, _ := c.ptr(addr, PermWrite)
	return c.rmwPtr(p, addr, bytes, op)
}

func (c *CPU) rmwPtr(p unsafe.Pointer, addr uint64, bytes int, op func(uint64) uint64) uint64 {
	m := ones(uint32(bytes * 8))
	switch bytes {
	case 8:
		for {
			cur := atomic.LoadUint64((*uint64)(p))
			if atomic.CompareAndSwapUint64((*uint64)(p), cur, op(cur)) {
				return cur
			}
		}
	case 4:
		for {
			cur := atomic.LoadUint32((*uint32)(p))
			if atomic.CompareAndSwapUint32((*uint32)(p), cur, uint32(op(uint64(cur)))) {
				return uint64(cur)
			}
		}
	default:
		w, sh := word(p, addr)
		for {
			cw := atomic.LoadUint32(w)
			cur := uint64(cw>>sh) & m
			nwWord := cw&^(uint32(m)<<sh) | uint32(op(cur)&m)<<sh
			if atomic.CompareAndSwapUint32(w, cw, nwWord) {
				return cur
			}
		}
	}
}

// 16-byte atomics have no host instruction that Go exposes: they take a
// lock. Plain stores by other threads are not ordered against them, which
// only matters for programs that mix both on the same memory.
var locks128 [64]sync.Mutex

func lock128(addr uint64) *sync.Mutex { return &locks128[addr>>4%64] }

func (c *CPU) load128Atomic(addr uint64) (lo, hi uint64, ok bool) {
	p, ok := c.ptr(addr, PermRead)
	if !ok {
		return 0, 0, false
	}
	l := lock128(addr)
	l.Lock()
	lo, hi = *(*uint64)(p), *(*uint64)(unsafe.Add(p, 8))
	l.Unlock()
	return lo, hi, true
}

func (c *CPU) cas128Value(addr uint64, old, nw [2]uint64) [2]uint64 {
	p, _ := c.ptr(addr, PermWrite)
	l := lock128(addr)
	l.Lock()
	defer l.Unlock()
	lo, hi := (*uint64)(p), (*uint64)(unsafe.Add(p, 8))
	cur := [2]uint64{*lo, *hi}
	if cur == old {
		*lo, *hi = nw[0], nw[1]
	}
	return cur
}

func (c *CPU) cas128(addr uint64, old, nw [2]uint64) bool {
	return c.cas128Value(addr, old, nw) == old
}
