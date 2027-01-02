package kernel

import (
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// When a fault finds the container's memory used up, Linux does not give up
// at once: the allocation reclaims, and waits (it stalls: PSI's "full"), and
// only then its OOM killer picks a process to kill by how much memory it has
// and its oom_score_adj. Android counts on that: lmkd sees the stall
// (mempressure.go) and kills cached apps first, and never what has -1000
// (init, servicemanager and the like), without which Android stops.
//
// So for Android, a fault without memory waits here for memory to come
// free, and then kills as Linux would. Elsewhere the process that faulted is
// killed, as before.

// oomWait is how long a fault waits for memory before the OOM killer kills,
// and again after it killed, for the victim's memory.
const oomWait = 2 * time.Second

// oomPoll is how often a waiting fault looks at free memory.
const oomPoll = 20 * time.Millisecond

// reserveMemory keeps the last of memory, below the min watermark, for the
// kernel, as Linux does: what it allocates for a process in a system call
// (the pages a read fills, a signal's frame, page tables) cannot wait, and
// without memory the call fails, or the process dies of SIGSEGV. So for
// Android a fault of the program's waits before it takes from there.
func (t *Thread) reserveMemory() {
	k := t.P.k
	if !k.Android {
		return
	}
	if p := k.memPressure(); p.free() < p.wm.min {
		t.waitForMemory()
	}
}

// waitForMemory waits for memory for a fault that found none; true: there
// may be some now (or a signal came), and the fault is to be tried again.
// false: the thread's process is to be killed.
func (t *Thread) waitForMemory() bool {
	k := t.P.k
	if !k.Android {
		return false
	}
	p := k.memPressure()
	free0 := p.free()
	if free0 >= p.wm.low {
		return false // memory is free, and yet none came: waiting brings none
	}
	enough := func() bool {
		f := p.free()
		return f >= p.wm.low || f >= free0+256 // 1 MiB came free
	}
	killed := false
	deadline := time.Now().Add(oomWait)
	for !enough() {
		if time.Now().After(deadline) {
			v := k.oomVictim()
			if killed || v == nil || v == t.P {
				return false
			}
			k.reportOOM(v, v.Comm, uint64(v.MM.RSS()))
			v.signal(SigInfo{Signo: SIGKILL})
			killed = true
			deadline = time.Now().Add(oomWait)
		}
		start := time.Now()
		err := t.Block(nil, oomPoll)
		p.stalled(time.Since(start))
		if err == EINTR {
			return true // a signal: handled (and the fault again), or the end
		}
	}
	return true
}

// oomVictim is the process that Linux's OOM killer would kill
// (oom_badness): the one with the most memory, counting oom_score_adj as
// thousandths of all memory, and never one with -1000; nil if none.
func (k *Kernel) oomVictim() *Process {
	total := int64(k.M.Mem.Size / 4096)
	k.mu.Lock()
	procs := make([]*Process, 0, len(k.procs))
	for _, p := range k.procs {
		procs = append(procs, p)
	}
	k.mu.Unlock()
	var best *Process
	var bestPoints int64
	for _, p := range procs {
		adj := int64(p.oomScoreAdj.Load())
		if adj == -1000 || p.MM == nil {
			continue
		}
		p.mu.Lock()
		gone := p.exiting || p.zombie
		p.mu.Unlock()
		if gone {
			continue
		}
		points := int64(p.MM.RSS()) + adj*total/1000
		if best == nil || points > bestPoints {
			best, bestPoints = p, points
		}
	}
	return best
}
