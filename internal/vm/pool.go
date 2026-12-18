package vm

import (
	"sync"
	"sync/atomic"
	"time"
)

// vpPool hands out virtual processors. A partition has far fewer VPs (240 at
// most on x64) than a container may have threads, so a VP is not tied to a
// thread for life: when the pool is empty, threads blocked in a system call
// are asked (through want) to give theirs up, and if that does not help the
// running ones are made to take turns.
type vpPool struct {
	mu      sync.Mutex
	free    []uint32
	waiters []chan uint32 // oldest first; each has capacity 1

	want     chan struct{} // received by a blocked thread that can park
	starving atomic.Int32  // waiters that want alone could not satisfy
	victim   atomic.Uint32
	n        uint32
}

// starveAfter is how long a waiter relies on blocked threads before it
// interrupts running ones; it is also the resulting time slice.
const starveAfter = 5 * time.Millisecond

func (p *vpPool) init(n uint32) {
	p.n = n
	p.want = make(chan struct{})
	for i := int(n) - 1; i >= 0; i-- {
		p.free = append(p.free, uint32(i))
	}
}

// VPWanted fires when a thread needs a VP and none is free. A blocked thread
// that receives from it must Park its vCPU.
func (p *vpPool) VPWanted() <-chan struct{} { return p.want }

// Starving reports that running threads should yield their VPs.
func (p *vpPool) Starving() bool { return p.starving.Load() > 0 }

// ShouldYield reports that the thread of v should give its VP to one that
// waits for it: more threads are runnable than there are VPs, and v has had
// its VP for a time slice. A thread that yielded after every system call
// would wait behind all the others each time.
func (v *VCPU) ShouldYield() bool {
	return v.m.Starving() && time.Since(v.bound) >= starveAfter
}

func (p *vpPool) put(idx uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.waiters) > 0 {
		p.waiters[0] <- idx
		p.waiters = p.waiters[1:]
		return
	}
	p.free = append(p.free, idx)
}

func (p *vpPool) get(cancel func(uint32)) uint32 {
	p.mu.Lock()
	if n := len(p.free); n > 0 {
		idx := p.free[n-1]
		p.free = p.free[:n-1]
		p.mu.Unlock()
		return idx
	}
	ch := make(chan uint32, 1)
	p.waiters = append(p.waiters, ch)
	p.mu.Unlock()

	want := p.want
	starving := false
	tick := time.NewTicker(starveAfter)
	defer tick.Stop()
	for {
		select {
		case idx := <-ch:
			if starving {
				p.starving.Add(-1)
			}
			return idx
		case want <- struct{}{}:
			// One VP is on its way, perhaps to an older waiter. Ask again
			// only if it did not come to us by the next tick.
			want = nil
		case <-tick.C:
			want = p.want
			if !starving {
				starving = true
				p.starving.Add(1)
			}
			cancel(p.victim.Add(1) % p.n)
		}
	}
}

// acquire takes a VP from the pool (blocking) for v and binds it (see
// bindVP).
func (m *Machine) acquire(v *VCPU) error {
	idx := m.get(func(i uint32) { m.cancelVP(i) })
	if err := m.bindVP(v, idx); err != nil {
		m.put(idx)
		return err
	}
	atomic.StoreUint32(&v.Index, idx)
	v.bound = time.Now()
	return nil
}

// AcquireVCPU takes a VP from the pool (blocking) and prepares it for user
// mode.
func (m *Machine) AcquireVCPU() (*VCPU, error) {
	v := &VCPU{m: m}
	if err := m.acquire(v); err != nil {
		return nil, err
	}
	if err := v.initMode(); err != nil {
		v.Release()
		return nil, err
	}
	return v, nil
}

// Release returns the VP to the pool.
func (v *VCPU) Release() {
	if !v.parked {
		v.parked = true
		v.m.unbindVP(v)
		v.m.put(v.Index)
	}
}

// Park saves the user context and gives the VP up until Unpark. The vCPU
// must be stopped in a trap or after a cancel.
func (v *VCPU) Park() error {
	if v.parked {
		return nil
	}
	if err := v.GetRegs(&v.saved); err != nil {
		return err
	}
	v.Release()
	return nil
}

// Unpark takes a VP again (blocking), usually a different one, and restores
// the user context. The address space root must be set again and the TLB
// flushed before the next Run; resetting root and FlushGen causes both.
func (v *VCPU) Unpark() error {
	if !v.parked {
		return nil
	}
	if err := v.m.acquire(v); err != nil {
		return err
	}
	v.parked = false
	v.root = 0
	v.FlushGen = ^uint64(0)
	if err := v.initMode(); err != nil {
		return err
	}
	return v.SetRegs(&v.saved)
}

// Cancel makes a running vCPU leave the guest. It may be called from other
// threads; hitting a VP that has just changed hands is harmless, because
// every thread tolerates spurious cancels.
func (v *VCPU) Cancel() error { return v.m.cancelVP(atomic.LoadUint32(&v.Index)) }

// NumVP returns the number of virtual processors of the partition.
func (m *Machine) NumVP() uint32 { return m.n }

// SavedRegs returns the user context saved by the last Park. Valid while
// the vCPU is parked.
func (v *VCPU) SavedRegs() Regs { return v.saved }

// Parked reports whether the vCPU has given up its VP (see Park).
func (v *VCPU) Parked() bool { return v.parked }
