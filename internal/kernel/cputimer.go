package kernel

import (
	"encoding/binary"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// Timers that count CPU time: ITIMER_VIRTUAL, ITIMER_PROF, POSIX timers and
// clock_nanosleep with the CPU clocks, RLIMIT_CPU.
//
// Nothing here counts ticks. An alarm looks at the clock of its thread or
// process, and sleeps for as long as the rest takes at least: the rest
// divided by the number of threads that run. While none of them runs there is
// no timer at all; the thread that runs next starts it again (cpuClock.watch).

const (
	ITIMER_REAL    = 0
	ITIMER_VIRTUAL = 1
	ITIMER_PROF    = 2
)

// cpuAlarm goes off when a CPU clock reaches next. All fields but fire are
// under cpuAlarms.mu once it is armed.
type cpuAlarm struct {
	k    *Kernel // of the whole container, if set
	p    *Process
	t    *Thread // the thread whose clock it is; nil: the process's
	user bool    // only user time counts

	next     time.Duration
	interval time.Duration // 0: once
	// fire is called without locks, with how many further intervals have
	// passed. It must not block.
	fire func(overrun int)
}

func (a *cpuAlarm) now() time.Duration {
	var c cpuTimes
	if a.k != nil {
		c = a.k.cpuTimes()
	} else if a.t != nil {
		c = a.t.cpu.read()
	} else {
		c = a.p.cpuTimes()
	}
	if a.user {
		return c.user
	}
	return c.total()
}

// clocks are the clocks of the threads that a counts.
func (a *cpuAlarm) clocks() []*cpuClock {
	if a.k != nil {
		a.k.mu.Lock()
		defer a.k.mu.Unlock()
		cs := make([]*cpuClock, 0, len(a.k.threads))
		for _, t := range a.k.threads {
			cs = append(cs, &t.cpu)
		}
		return cs
	}
	if a.t != nil {
		return []*cpuClock{&a.t.cpu}
	}
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	cs := make([]*cpuClock, 0, len(a.p.threads))
	for _, t := range a.p.threads {
		cs = append(cs, &t.cpu)
	}
	return cs
}

// cpuAlarms are the armed alarms of a container.
type cpuAlarms struct {
	mu     sync.Mutex
	list   map[*cpuAlarm]struct{}
	timer  *time.Timer
	kicked atomic.Bool
}

// arm starts a, or changes when it goes off: when its clock reaches next,
// then every interval.
func (s *cpuAlarms) arm(a *cpuAlarm, next, interval time.Duration) {
	s.mu.Lock()
	if s.list == nil {
		s.list = map[*cpuAlarm]struct{}{}
	}
	a.next, a.interval = next, interval
	s.list[a] = struct{}{}
	s.mu.Unlock()
	s.check()
}

func (s *cpuAlarms) disarm(a *cpuAlarm) {
	s.mu.Lock()
	delete(s.list, a)
	s.mu.Unlock()
}

// left returns what timer_gettime and getitimer say about a.
func (s *cpuAlarms) left(a *cpuAlarm) (value, interval time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.list[a]; ok {
		value = max(a.next-a.now(), time.Nanosecond)
	}
	return value, a.interval
}

// drop disarms everything of p, or of the thread t of it.
func (s *cpuAlarms) drop(p *Process, t *Thread) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for a := range s.list {
		if a.p == p && (t == nil || a.t == t) {
			delete(s.list, a)
		}
	}
}

// kick looks at the alarms soon: a thread runs again that one of them waits
// for.
func (s *cpuAlarms) kick() {
	if !s.kicked.Swap(true) {
		go s.check()
	}
}

// cpuAlarmMin keeps the timers apart.
const cpuAlarmMin = 500 * time.Microsecond

// check lets the alarms that are due go off and sets the timer for the rest.
func (s *cpuAlarms) check() {
	type due struct {
		a       *cpuAlarm
		overrun int
	}
	var dues []due
	s.mu.Lock()
	s.kicked.Store(false)
	wait := time.Duration(-1)
	for a := range s.list {
		left := a.next - a.now()
		if left <= 0 {
			if a.interval <= 0 {
				delete(s.list, a)
				dues = append(dues, due{a, 0})
				continue
			}
			n := -left / a.interval
			a.next += (n + 1) * a.interval
			left = a.next - a.now()
			dues = append(dues, due{a, int(n)})
		}
		running := time.Duration(0)
		cs := a.clocks()
		for _, c := range cs {
			if c.counting() {
				running++
			}
		}
		if running == 0 {
			// Ask to be told, then look again: one may have started between.
			for _, c := range cs {
				c.watch.Store(s)
			}
			for _, c := range cs {
				if c.counting() {
					running++
				}
			}
		}
		if running > 0 {
			if d := max(left/running, cpuAlarmMin); wait < 0 || d < wait {
				wait = d
			}
		}
	}
	if s.timer != nil {
		s.timer.Stop()
	}
	if wait >= 0 {
		if s.timer == nil {
			s.timer = time.AfterFunc(wait, s.check)
		} else {
			s.timer.Reset(wait)
		}
	}
	s.mu.Unlock()
	for _, d := range dues {
		d.a.fire(d.overrun)
	}
}

// counting reports whether the clock runs.
func (c *cpuClock) counting() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mode >= cpuUser
}

// cpuClockOf returns the alarm for a CPU clock id of clock_gettime, not armed
// and without fire. ok is false if clock is not one.
func (t *Thread) cpuClockOf(clock int) (a *cpuAlarm, ok bool, err error) {
	switch {
	case clock == 2: // CLOCK_PROCESS_CPUTIME_ID
		return &cpuAlarm{p: t.P}, true, nil
	case clock == 3: // CLOCK_THREAD_CPUTIME_ID
		return &cpuAlarm{p: t.P, t: t}, true, nil
	case clock >= 0:
		return nil, false, nil
	}
	// The clock of another process or thread: ~pid<<3 | 4 (thread) | kind.
	id := ^(clock >> 3)
	kind := clock & 3
	if kind == 3 { // CLOCKFD
		return nil, true, EINVAL
	}
	a = &cpuAlarm{p: t.P, user: kind == 1} // PROF, VIRT, SCHED
	if clock&4 != 0 {
		a.t = t
		if id != 0 {
			a.t = t.P.k.Thread(id)
		}
		if a.t == nil || a.t.P != t.P {
			return nil, true, EINVAL
		}
	} else if id != 0 {
		if a.p = t.P.k.Process(id); a.p == nil {
			return nil, true, EINVAL
		}
	}
	return a, true, nil
}

// cpuItimer is ITIMER_VIRTUAL or ITIMER_PROF of p, not necessarily armed.
func (p *Process) cpuItimer(which int) *cpuAlarm {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := which - ITIMER_VIRTUAL
	if p.cpuItimers[i] == nil {
		sig := SIGPROF
		if which == ITIMER_VIRTUAL {
			sig = SIGVTALRM
		}
		p.cpuItimers[i] = &cpuAlarm{p: p, user: which == ITIMER_VIRTUAL, fire: func(int) {
			p.signalBusy(SigInfo{Signo: sig, Code: SI_KERNEL})
		}}
	}
	return p.cpuItimers[i]
}

func readItimerval(b []byte) (interval, value time.Duration) {
	le := binary.LittleEndian
	tv := func(b []byte) time.Duration {
		return time.Duration(le.Uint64(b))*time.Second + time.Duration(le.Uint64(b[8:]))*time.Microsecond
	}
	return tv(b), tv(b[16:])
}

func itimerval(interval, value time.Duration) []byte {
	b := make([]byte, 32)
	for i, d := range []time.Duration{interval, value} {
		if d > 0 {
			d = max(d, time.Microsecond) // armed
		}
		binary.LittleEndian.PutUint64(b[16*i:], uint64(d/time.Second))
		binary.LittleEndian.PutUint64(b[16*i+8:], uint64(d%time.Second/time.Microsecond))
	}
	return b
}

func (t *Thread) sysGetitimer(which int, cur uint64) uint64 {
	b, err := t.itimer(which)
	if err != nil {
		return errno(err)
	}
	return errno(t.P.MM.CopyOut(cur, b))
}

// itimerLeftLocked returns what is left of the ITIMER_REAL timer, 0 if it is
// not armed. The caller holds p.mu.
func (p *Process) itimerLeftLocked() time.Duration {
	if p.itimer == nil {
		return 0
	}
	return max(p.itimerNext-monotonicNow(), time.Microsecond)
}

// alarmSeconds is d as alarm returns it: rounded, but never 0 for a timer
// that is armed.
func alarmSeconds(d time.Duration) uint64 {
	if d > 0 && d < time.Second {
		return 1
	}
	return uint64((d + time.Second/2) / time.Second)
}

func (t *Thread) itimer(which int) ([]byte, error) {
	p := t.P
	switch which {
	case ITIMER_REAL:
		p.mu.Lock()
		defer p.mu.Unlock()
		return itimerval(p.itimerIval, p.itimerLeftLocked()), nil
	case ITIMER_VIRTUAL, ITIMER_PROF:
		value, interval := p.k.alarms.left(p.cpuItimer(which))
		return itimerval(interval, value), nil
	}
	return nil, EINVAL
}

func (t *Thread) sysSetitimer(which int, newv, oldv uint64) uint64 {
	p := t.P
	old, err := t.itimer(which)
	if err != nil {
		return errno(err)
	}
	var b [32]byte // a null pointer disarms, as on Linux
	if newv != 0 {
		if err := p.MM.CopyIn(newv, b[:]); err != nil {
			return errno(EFAULT)
		}
	}
	le := binary.LittleEndian
	if le.Uint64(b[8:]) >= 1e6 || le.Uint64(b[24:]) >= 1e6 || int64(le.Uint64(b[0:])) < 0 || int64(le.Uint64(b[16:])) < 0 {
		return errno(EINVAL)
	}
	interval, value := readItimerval(b[:])
	if which == ITIMER_REAL {
		p.mu.Lock()
		p.armItimerLocked(value, interval)
		p.mu.Unlock()
	} else if a := p.cpuItimer(which); value > 0 {
		p.k.alarms.arm(a, a.now()+value, interval)
	} else {
		p.k.alarms.disarm(a)
	}
	if oldv != 0 {
		return errno(p.MM.CopyOut(oldv, old))
	}
	return 0
}

// sleepCPU is clock_nanosleep on the clock of a.
func (t *Thread) sleepCPU(a *cpuAlarm, abs bool, d time.Duration, rem uint64) uint64 {
	if a.t == t {
		return errno(EINVAL) // a thread cannot wait for its own clock
	}
	if !abs {
		d += a.now()
	}
	ch := make(chan struct{}, 1)
	a.fire = func(int) { ch <- struct{}{} }
	s := &t.P.k.alarms
	s.arm(a, d, 0)
	defer s.disarm(a)
	for a.now() < d {
		if err := t.Block(ch, -1); err == EINTR {
			if !abs && rem != 0 {
				left := max(d-a.now(), 0)
				var b [16]byte
				binary.LittleEndian.PutUint64(b[0:], uint64(left/time.Second))
				binary.LittleEndian.PutUint64(b[8:], uint64(left%time.Second))
				t.P.MM.CopyOut(rem, b[:])
			}
			return errno(EINTR)
		}
	}
	return 0
}

// limitCPU enforces RLIMIT_CPU: SIGXCPU at the soft limit and every second
// from then on, SIGKILL at the hard limit.
func (p *Process) limitCPU() {
	const RLIMIT_CPU = 0
	lim := p.rlimit(RLIMIT_CPU)
	p.mu.Lock()
	a := p.cpuLimit
	if a == nil && lim != defaultRlimit(RLIMIT_CPU) {
		a = &cpuAlarm{p: p}
		a.fire = func(int) {
			lim := p.rlimit(RLIMIT_CPU)
			if used := a.now(); lim[1] != rlimInfinity && used >= time.Duration(lim[1])*time.Second {
				p.signal(SigInfo{Signo: SIGKILL, Code: SI_KERNEL})
			} else if lim[0] != rlimInfinity && used >= time.Duration(lim[0])*time.Second {
				p.signalBusy(SigInfo{Signo: SIGXCPU, Code: SI_KERNEL})
			}
		}
		p.cpuLimit = a
	}
	p.mu.Unlock()
	if a == nil {
		return
	}
	first := min(lim[0], lim[1])
	if first > 1<<32 {
		p.k.alarms.disarm(a)
		return
	}
	p.k.alarms.arm(a, time.Duration(max(first, 1))*time.Second, time.Second)
}

// signalBusy sends a process-directed signal, to a thread that runs if one
// does: that is the one that used the time.
func (p *Process) signalBusy(si SigInfo) {
	p.mu.Lock()
	var busy *Thread
	for _, t := range p.threads {
		if t.sigmask.Load()&sigBit(si.Signo) == 0 && t.cpu.counting() {
			busy = t
			break
		}
	}
	p.mu.Unlock()
	p.signalTo(si, busy)
}
