package kernel

// Stopping all guest threads at safe points, for checkpoints (see
// checkpoint.go).

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shibukawa/bacon/internal/vm"
)

// ---- stopping the threads ----

// freezer stops the kernel's threads for a fork. Every thread goroutine (and
// every outside caller that changes kernel state, see enter) counts as
// active; a requested fork waits until none is: each thread then sits at a
// freeze point with its user context saved, and no kernel code runs.
type freezer struct {
	mu     sync.Mutex
	cond   sync.Cond // L is &mu
	req    bool      // a fork is in progress
	reqA   atomic.Bool
	active int

	pauseMu sync.Mutex // serializes Pause and Resume
	paused  bool       // the threads stay frozen until Resume
}

func (f *freezer) requested() bool { return f.reqA.Load() }

// Freeze points (threadSnap.kind).
const (
	freezeUser      = iota // between system calls: the copy resumes as is
	freezeSyscall          // blocked in a system call: the copy runs it again
	freezeVfork            // in vfork, waiting for the child: the copy returns its PID once the child's copy lets go
	freezeVforkDone        // like freezeVfork, but the context already returns from the call
)

type threadSnap struct {
	regs  vm.Regs
	kind  int
	child *Process // freezeVfork
}

// enter marks an outside caller (Spawn) that changes kernel state; it waits
// for a fork in progress to finish.
func (k *Kernel) enter() {
	k.fz.mu.Lock()
	for k.fz.req {
		k.fz.cond.Wait()
	}
	k.fz.active++
	k.fz.mu.Unlock()
}

func (k *Kernel) leave() {
	k.fz.mu.Lock()
	k.fz.active--
	k.fz.cond.Broadcast()
	k.fz.mu.Unlock()
}

// freezePoint stops the calling thread while a fork is in progress. The VP
// is given up (Park), which saves the user context for the copy; the thread
// stays parked afterwards, the caller unparks it when it needs the VP.
func (t *Thread) freezePoint(kind int, child *Process) {
	k := t.P.k
	if !t.vcpu.Parked() {
		if err := t.vcpu.Park(); err != nil {
			t.fatal(err)
			return
		}
	}
	defer t.cpu.enter(t.cpu.enter(cpuIdle))
	snap := &threadSnap{regs: t.vcpu.SavedRegs(), kind: kind, child: child}
	switch kind {
	case freezeSyscall:
		snap.regs.RewindSyscall(&t.exc)
	case freezeVfork:
		snap.regs.FinishSyscall(&t.exc)
		snap.regs.SetRet(uint64(child.PID))
	}
	k.fz.mu.Lock()
	if k.fz.req {
		t.snap = snap
		k.fz.active--
		k.fz.cond.Broadcast()
		for k.fz.req {
			k.fz.cond.Wait()
		}
		t.snap = nil
		k.fz.active++
	}
	k.fz.mu.Unlock()
}

// freezeTimeout bounds how long a fork waits for the threads to stop.
const freezeTimeout = 30 * time.Second

// freeze stops all threads (see freezer). thaw undoes it.
func (k *Kernel) freeze() error {
	k.fz.mu.Lock()
	for k.fz.req {
		k.fz.cond.Wait() // one fork at a time
	}
	k.fz.req = true
	k.fz.reqA.Store(true)
	k.fz.mu.Unlock()
	deadline := time.Now().Add(freezeTimeout)
	pause := 20 * time.Microsecond
	for {
		k.fz.mu.Lock()
		done := k.fz.active == 0
		k.fz.mu.Unlock()
		if done {
			return nil
		}
		if time.Now().After(deadline) {
			k.thaw()
			return errors.New("kernel: timed out stopping the container's threads")
		}
		// Kick the threads that have not stopped yet. Repeated, because a
		// cancel just before a thread enters the guest can be lost, and new
		// threads may appear meanwhile.
		k.mu.Lock()
		ts := make([]*Thread, 0, len(k.threads))
		for _, t := range k.threads {
			ts = append(ts, t)
		}
		k.mu.Unlock()
		for _, t := range ts {
			k.fz.mu.Lock()
			stopped := t.snap != nil
			k.fz.mu.Unlock()
			if !stopped {
				t.interrupt()
			}
		}
		time.Sleep(pause)
		pause = min(2*pause, 2*time.Millisecond)
	}
}

func (k *Kernel) thaw() {
	k.fz.mu.Lock()
	k.fz.req = false
	k.fz.reqA.Store(false)
	k.fz.cond.Broadcast()
	k.fz.mu.Unlock()
}

// ---- docker pause ----

// Pause stops all threads at their freeze points until Resume, as the cgroup
// freezer does for docker pause. Signals sent meanwhile stay pending, and a
// kill takes effect once the container is resumed. Pausing a paused kernel
// does nothing.
func (k *Kernel) Pause() error {
	k.fz.pauseMu.Lock()
	defer k.fz.pauseMu.Unlock()
	if k.fz.paused {
		return nil
	}
	if !k.Running() {
		return errors.New("kernel: the container is not running")
	}
	if err := k.freeze(); err != nil {
		return err
	}
	k.fz.paused = true
	return nil
}

// Resume lets the threads stopped by Pause go on.
func (k *Kernel) Resume() {
	k.fz.pauseMu.Lock()
	defer k.fz.pauseMu.Unlock()
	if !k.fz.paused {
		return
	}
	k.fz.paused = false
	k.thaw()
}

// Paused reports whether Pause stopped the threads.
func (k *Kernel) Paused() bool {
	k.fz.pauseMu.Lock()
	defer k.fz.pauseMu.Unlock()
	return k.fz.paused
}
