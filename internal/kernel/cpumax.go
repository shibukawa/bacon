package kernel

import (
	"sync"
	"sync/atomic"
	"time"
)

// Throttling the container to cpu.max, as the CFS bandwidth controller
// does: in each period, the threads together get quota of CPU time; once
// they used it up, none of them runs in the guest until the next period.
//
// A goroutine of the kernel (govern) keeps the periods while there is a
// quota. CPU time is what the threads measure themselves (cputime.go), less
// the time in files of the host, which is mostly waiting. Like cpuAlarm, it
// looks again when the quota could be used up at the earliest: what is left
// divided by the threads that run. When it is, it marks the container
// throttled and kicks the threads out of the guest; each one then waits at
// its next return to the guest (throttleWait), where it still takes part in
// forks and pauses and answers SIGKILL. A thread in a system call finishes
// it first, as on Linux. Time used beyond the quota is paid back in the
// next period, up to one quota, so the average stays quota/period.

// cpuGovernor is the state of throttling (Kernel.gov).
type cpuGovernor struct {
	on atomic.Bool // throttled now

	mu      sync.Mutex
	release chan struct{} // closed when the throttling ends; nil: not throttled
	running bool          // govern runs
	nudge   chan struct{} // the limits changed
	since   time.Time     // when the throttling began

	// cpu.stat
	periods, throttled uint64
	throttledTime      time.Duration
}

// cpuLimits returns the CPU limits now.
func (k *Kernel) cpuLimits() CPULimits {
	k.cpuMu.Lock()
	defer k.cpuMu.Unlock()
	return k.CPU
}

// SetCPULimits changes the CPU limits of the container, also while it
// runs (docker update): cpu.max takes effect from the next period on, a new
// cpuset at once for sched_getaffinity and the cgroup's files.
func (k *Kernel) SetCPULimits(l CPULimits) {
	l.Cpus = append([]int(nil), l.Cpus...)
	if len(l.Cpus) == 0 {
		l.Cpus = nil
	}
	k.cpuMu.Lock()
	k.CPU = l
	k.cpuMu.Unlock()
	g := &k.gov
	g.mu.Lock()
	if g.nudge != nil {
		select {
		case g.nudge <- struct{}{}:
		default:
		}
	}
	g.mu.Unlock()
	k.startGovernor()
}

// quotaPeriod returns cpu.max as durations; quota 0: no limit.
func (k *Kernel) quotaPeriod() (quota, period time.Duration) {
	l := k.cpuLimits()
	if l.Quota <= 0 {
		return 0, 0
	}
	period = time.Duration(l.Period) * time.Microsecond
	if period <= 0 {
		period = 100 * time.Millisecond
	}
	return time.Duration(l.Quota) * time.Microsecond, period
}

// startGovernor starts govern if there is a quota and it does not run yet.
func (k *Kernel) startGovernor() {
	if q, _ := k.quotaPeriod(); q == 0 {
		return
	}
	g := &k.gov
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.running {
		return
	}
	select {
	case <-k.done:
		return
	default:
	}
	g.running = true
	if g.nudge == nil {
		g.nudge = make(chan struct{}, 1)
	}
	go k.govern()
}

// cpuBusy is the CPU time that counts against the quota.
func (k *Kernel) cpuBusy() time.Duration {
	c := k.cpuTimes()
	return c.total() - c.file
}

// cpuRunners counts the threads that run now (in the guest or in this
// kernel), at least 1.
func (k *Kernel) cpuRunners() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	n := 0
	for _, t := range k.threads {
		if t.cpu.running(false) {
			n++
		}
	}
	return max(n, 1)
}

// govern keeps the periods of cpu.max until there is no quota or the
// container ended.
func (k *Kernel) govern() {
	g := &k.gov
	tm := time.NewTimer(time.Hour)
	defer tm.Stop()
	var debt time.Duration
	for {
		quota, period := k.quotaPeriod()
		if quota == 0 {
			g.mu.Lock()
			g.unthrottleLocked(time.Now())
			// Checked again under mu: SetCPULimits may just have set one.
			if q, _ := k.quotaPeriod(); q == 0 {
				g.running = false
				g.mu.Unlock()
				return
			}
			g.mu.Unlock()
			continue
		}
		start := time.Now()
		end := start.Add(period)
		base := k.cpuBusy()
		budget := quota - min(debt, quota)
		changed := false
		var used time.Duration
		for {
			now := time.Now()
			used = k.cpuBusy() - base
			if !g.on.Load() && used >= budget {
				g.throttle(now)
				k.kickAll()
			}
			if !now.Before(end) {
				break
			}
			wait := end.Sub(now)
			if !g.on.Load() {
				wait = min(wait, max((budget-used)/time.Duration(k.cpuRunners()), cpuPollMin))
			}
			tm.Reset(wait)
			select {
			case <-tm.C:
				continue
			case <-g.nudge:
				changed = true
			case <-k.done:
				g.mu.Lock()
				g.unthrottleLocked(time.Now())
				g.running = false
				g.mu.Unlock()
				return
			}
			if !tm.Stop() {
				select {
				case <-tm.C:
				default:
				}
			}
			break
		}
		now := time.Now()
		g.mu.Lock()
		if used > 0 {
			g.periods++
		}
		if g.release != nil {
			g.throttled++
		}
		g.unthrottleLocked(now)
		g.mu.Unlock()
		debt = max(used-budget, 0)
		if changed {
			debt = 0
		}
	}
}

func (g *cpuGovernor) throttle(now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.release == nil {
		g.release = make(chan struct{})
		g.since = now
		g.on.Store(true)
	}
}

// unthrottleLocked ends the throttling, if any. Called with mu held.
func (g *cpuGovernor) unthrottleLocked(now time.Time) {
	if g.release == nil {
		return
	}
	g.throttledTime += now.Sub(g.since)
	g.on.Store(false)
	close(g.release)
	g.release = nil
}

// waitChan returns the channel that is closed when the throttling ends, or
// nil if the container is not throttled.
func (g *cpuGovernor) waitChan() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.release == nil {
		return nil
	}
	return g.release
}

// stat returns nr_periods, nr_throttled and throttled time for cpu.stat.
func (g *cpuGovernor) stat() (periods, throttled uint64, d time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	d = g.throttledTime
	if g.release != nil {
		d += time.Since(g.since)
	}
	return g.periods, g.throttled, d
}

// kickAll gets the threads out of the guest, as kickOthers does: a cancel
// just before a VP enters the guest may be lost, so it is repeated until
// each has left once.
func (k *Kernel) kickAll() {
	type target struct {
		t     *Thread
		exits uint64
	}
	k.mu.Lock()
	var ts []target
	for _, t := range k.threads {
		if n := t.exits.Load(); t.inGuest.Load() {
			ts = append(ts, target{t, n})
		}
	}
	k.mu.Unlock()
	for _, w := range ts {
		t := w.t
		for i := 0; i < 200 && t.inGuest.Load() && t.exits.Load() == w.exits; i++ {
			if v := t.vcpu; v != nil {
				v.Cancel()
			}
			if i > 0 {
				time.Sleep(20 * time.Microsecond)
			}
		}
	}
}

// throttleWait holds the thread while the container is throttled. It
// leaves the VP to others meanwhile and returns with it parked (the caller
// unparks it, as after freezePoint). A fork or pause stops the thread here;
// a kill or a signal returns early, so that a fatal one acts at once (the
// caller comes back here before it runs guest code).
func (t *Thread) throttleWait() {
	ch := t.P.k.gov.waitChan()
	if ch == nil {
		return
	}
	if !t.vcpu.Parked() {
		if err := t.vcpu.Park(); err != nil {
			t.fatal(err)
			return
		}
	}
	defer t.cpu.enter(t.cpu.enter(cpuIdle))
	for {
		select {
		case <-ch:
			return
		case <-t.wake:
			if t.P.k.fz.requested() {
				t.freezePoint(freezeUser, nil)
				continue
			}
			if t.Interrupted() {
				return
			}
		}
	}
}
