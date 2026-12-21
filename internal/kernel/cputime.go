package kernel

import (
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// CPU time of threads, processes and the container.
//
// Each thread is always in one cpuMode; changing it charges the time since
// the last change. Time in the guest is user time, time in this kernel is
// system time. It is wall time: what the host takes away to run something
// else meanwhile is included.

type cpuMode uint8

const (
	cpuIdle  cpuMode = iota // waiting for something
	cpuReady                // could run, but waits for a VP
	cpuUser                 // in the guest
	cpuSys                  // in this kernel
	cpuFile                 // likewise, for a file of the host
)

// cpuTimes is an amount of CPU time. file is the part of sys that went into
// files of the host, which is mostly waiting.
type cpuTimes struct{ user, sys, file time.Duration }

func (a cpuTimes) add(b cpuTimes) cpuTimes {
	return cpuTimes{a.user + b.user, a.sys + b.sys, a.file + b.file}
}
func (a cpuTimes) total() time.Duration { return a.user + a.sys }

// cpuClock measures one thread. Only the thread changes the mode.
type cpuClock struct {
	mu    sync.Mutex
	mode  cpuMode
	since time.Time
	spent cpuTimes
	waits uint64 // times it went idle
	// watch, if set, is to be told when the clock starts to run again.
	watch atomic.Pointer[cpuAlarms]
}

// enter changes the mode and returns the previous one.
func (c *cpuClock) enter(m cpuMode) cpuMode {
	now := time.Now()
	c.mu.Lock()
	c.spent = c.at(now)
	old := c.mode
	if m == cpuIdle && old == cpuSys {
		c.waits++
	}
	c.mode, c.since = m, now
	c.mu.Unlock()
	if m >= cpuUser && c.watch.Load() != nil { // after the change: the alarms look at the mode
		if s := c.watch.Swap(nil); s != nil {
			s.kick()
		}
	}
	return old
}

// at is the time spent until now. Called with c.mu held.
func (c *cpuClock) at(now time.Time) cpuTimes {
	d := max(now.Sub(c.since), 0)
	switch c.mode {
	case cpuUser:
		return c.spent.add(cpuTimes{user: d})
	case cpuSys:
		return c.spent.add(cpuTimes{sys: d})
	case cpuFile:
		return c.spent.add(cpuTimes{sys: d, file: d})
	}
	return c.spent
}

// read returns the time spent so far, including the current stretch.
func (c *cpuClock) read() cpuTimes {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at(time.Now())
}

// runnable reports whether the thread runs or could run.
func (c *cpuClock) runnable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mode != cpuIdle
}

func (c *cpuClock) switches() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.waits
}

// cpuTimes returns the CPU time of the process, ended threads included.
func (p *Process) cpuTimes() cpuTimes {
	p.mu.Lock()
	defer p.mu.Unlock()
	sum := p.cpuGone
	for _, t := range p.threads {
		sum = sum.add(t.cpu.read())
	}
	return sum
}

// childTimes returns the CPU time of the children that were waited for, and
// of theirs.
func (p *Process) childTimes() cpuTimes {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cpuKids
}

// collect reaps the exited child c for a wait call of p.
func (p *Process) collect(c *Process) {
	d := c.cpuTimes().add(c.childTimes())
	p.mu.Lock()
	p.cpuKids = p.cpuKids.add(d)
	p.mu.Unlock()
	c.reap()
}

// cpuTimes returns the CPU time of the container since it started.
func (k *Kernel) cpuTimes() cpuTimes {
	k.mu.Lock()
	sum := k.cpuGone
	ps := make([]*Process, 0, len(k.procs))
	for _, p := range k.procs {
		ps = append(ps, p)
	}
	k.mu.Unlock()
	for _, p := range ps {
		sum = sum.add(p.cpuTimes())
	}
	return sum
}

// Usage is the resource use of a container.
type Usage struct {
	UserNs, SysNs    int64 // CPU time since it started
	FileNs           int64 // the part of SysNs for files of the host
	Threads          int
	RxBytes, TxBytes uint64 // traffic with the host and beyond
	RxReads, TxSends uint64 // pieces it came and went in

	ReadBytes, WriteBytes uint64 // file I/O, see ioCount
	Reads, Writes         uint64
}

// Usage returns the resource use of the container.
func (k *Kernel) Usage() Usage {
	c := k.cpuTimes()
	u := Usage{UserNs: int64(c.user), SysNs: int64(c.sys), FileNs: int64(c.file) + k.io.faults.Load()}
	k.mu.Lock()
	u.Threads = len(k.threads)
	k.mu.Unlock()
	u.RxBytes, u.RxReads = k.traffic.rxBytes.Load(), k.traffic.rxCount.Load()
	u.TxBytes, u.TxSends = k.traffic.txBytes.Load(), k.traffic.txCount.Load()
	u.ReadBytes, u.Reads = k.io.filesRead.bytes.Load(), k.io.filesRead.count.Load()
	u.WriteBytes, u.Writes = k.io.filesWrite.bytes.Load(), k.io.filesWrite.count.Load()
	return u
}

// OOMKills is how many processes the kernel killed because memory ran out
// (memory.events of the container's cgroup counts them as oom_kill).
func (k *Kernel) OOMKills() uint64 { return k.oomKills.Load() }

// taskCounts returns how many threads there are and how many are runnable.
func (k *Kernel) taskCounts() (runnable, total int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, t := range k.threads {
		if t.cpu.runnable() {
			runnable++
		}
	}
	return runnable, len(k.threads)
}

// cpuStat returns the CPU time and idle time of all processors together.
// Neither ever decreases.
func (k *Kernel) cpuStat() (used cpuTimes, idle time.Duration) {
	used = k.cpuTimes()
	all := k.monoNow() * time.Duration(runtime.NumCPU())
	k.mu.Lock()
	defer k.mu.Unlock()
	k.idleSeen = max(k.idleSeen, all-used.total())
	return used, k.idleSeen
}

// loadAvg is the load average over 1, 5 and 15 minutes. Linux samples the
// runnable threads every 5 seconds; here nothing runs in the background, so
// each reading averages the CPU use since the last one.
type loadAvg struct {
	mu   sync.Mutex
	at   time.Time
	cpu  time.Duration
	load [3]float64
}

func (l *loadAvg) update(now time.Time, cpu time.Duration) [3]float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	dt := now.Sub(l.at)
	if dt < 100*time.Millisecond {
		return l.load // too short to tell
	}
	n := max(float64(cpu-l.cpu)/float64(dt), 0)
	for i, minutes := range []float64{1, 5, 15} {
		decay := math.Exp(-dt.Minutes() / minutes)
		l.load[i] = l.load[i]*decay + n*(1-decay)
	}
	l.at, l.cpu = now, cpu
	return l.load
}

func (k *Kernel) loadAvg() [3]float64 {
	return k.load.update(time.Now(), k.cpuTimes().total())
}

// bootAt returns the wall-clock time at which CLOCK_MONOTONIC was 0.
func (k *Kernel) bootAt() time.Time {
	k.bootOnce.Do(func() { k.booted = time.Unix(0, int64(k.realNow()-k.monoNow())) })
	return k.booted
}
