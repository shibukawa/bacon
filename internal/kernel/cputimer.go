package kernel

import (
	"encoding/binary"
	"sync"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// Timers on CPU time: ITIMER_PROF (user and system time of the process),
// ITIMER_VIRTUAL (its user time), and POSIX timers on CPU clocks
// (CLOCK_PROCESS_CPUTIME_ID, CLOCK_THREAD_CPUTIME_ID, and those of other
// processes and threads), which Go's profiler uses per thread.
//
// CPU time is measured by the threads themselves (cputime.go), so nothing
// tells when a clock passes a value. A timer of the host wakes up when the
// clock could have reached it at the earliest: the time left, divided by
// the threads that run now, since each adds at most one second per second.
// If it has not, it waits again for what is left. Threads that wait pay
// one wake-up for each time left; a profiler of 100 Hz on an idle thread
// costs 100 a second while it is on.

const cpuPollMin = 100 * time.Microsecond

// cpuAlarm fires when a CPU clock reaches next, then every interval.
type cpuAlarm struct {
	mu       sync.Mutex
	clock    func() (time.Duration, bool) // the time now; false once it stopped for good
	par      func() int                   // threads that advance the clock now
	fire     func(overrun int)            // called without mu
	next     time.Duration                // 0: disarmed
	interval time.Duration
	timer    *time.Timer
	gen      uint64 // identifies the current arming
}

// set arms the alarm value from now (0 disarms it), then every interval.
func (a *cpuAlarm) set(value, interval time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.gen++
	if a.timer != nil {
		a.timer.Stop()
		a.timer = nil
	}
	a.interval, a.next = interval, 0
	if value <= 0 {
		return
	}
	now, ok := a.clock()
	a.next = now + value
	if ok {
		a.scheduleLocked(now)
	}
}

// get returns the CPU time left until it fires (0: disarmed) and the
// interval.
func (a *cpuAlarm) get() (left, interval time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.next == 0 {
		return 0, a.interval
	}
	now, _ := a.clock()
	return max(a.next-now, time.Nanosecond), a.interval
}

func (a *cpuAlarm) stop() { a.set(0, 0) }

func (a *cpuAlarm) scheduleLocked(now time.Duration) {
	wait := (a.next - now) / time.Duration(max(a.par(), 1))
	gen := a.gen
	a.timer = time.AfterFunc(max(wait, cpuPollMin), func() { a.check(gen) })
}

func (a *cpuAlarm) check(gen uint64) {
	a.mu.Lock()
	if gen != a.gen || a.next == 0 {
		a.mu.Unlock()
		return
	}
	now, ok := a.clock()
	if !ok {
		a.timer = nil // it can never fire
		a.mu.Unlock()
		return
	}
	if now < a.next {
		a.scheduleLocked(now)
		a.mu.Unlock()
		return
	}
	overrun := 0
	if a.interval > 0 {
		n := (now - a.next) / a.interval
		overrun = int(n)
		a.next += (n + 1) * a.interval
		a.scheduleLocked(now)
	} else {
		a.next, a.timer = 0, nil
	}
	fire := a.fire
	a.mu.Unlock()
	fire(overrun)
}

// running reports whether the thread runs now: in the guest or, unless
// user, in the kernel.
func (c *cpuClock) running(user bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mode == cpuUser || !user && (c.mode == cpuSys || c.mode == cpuFile)
}

// cpuRunning counts the threads of p that run now, at least 1.
func (p *Process) cpuRunning(user bool) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, t := range p.threads {
		if t.cpu.running(user) {
			n++
		}
	}
	return max(n, 1)
}

// runningThread returns a thread of p that runs now and does not block
// sig, or nil: a signal of CPU time goes to who spent it, as on Linux, where
// the tick that notices comes on the running thread (and profilers count
// the stack it interrupts).
func (p *Process) runningThread(sig int, user bool) *Thread {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, t := range p.threads {
		if t.sigmask.Load()&sigBit(sig) == 0 && t.cpu.running(user) {
			return t
		}
	}
	return nil
}

// processCPUAlarm makes an alarm on the CPU time of p, user time only if
// user.
func (p *Process) processCPUAlarm(user bool, fire func(int)) *cpuAlarm {
	return &cpuAlarm{
		clock: func() (time.Duration, bool) {
			c := p.cpuTimes()
			p.mu.Lock()
			gone := p.zombie
			p.mu.Unlock()
			if user {
				return c.user, !gone
			}
			return c.total(), !gone
		},
		par:  func() int { return p.cpuRunning(user) },
		fire: fire,
	}
}

// threadCPUAlarm makes an alarm on the CPU time of t, user time only if
// user.
func (t *Thread) threadCPUAlarm(user bool, fire func(int)) *cpuAlarm {
	return &cpuAlarm{
		clock: func() (time.Duration, bool) {
			c := t.cpu.read()
			if user {
				return c.user, !t.exited.Load()
			}
			return c.total(), !t.exited.Load()
		},
		par:  func() int { return 1 },
		fire: fire,
	}
}

// cpuClockOf resolves a CPU clock ID: CLOCK_PROCESS_CPUTIME_ID and
// CLOCK_THREAD_CPUTIME_ID of the caller, or ~pid<<3 | 4 (thread) | kind of
// another (kind 1, CPUCLOCK_VIRT, counts user time only). A thread's clock
// must be of the caller's process. It returns the thread or the process.
func (t *Thread) cpuClockOf(clock int) (th *Thread, p *Process, user bool, err error) {
	switch {
	case clock == 2:
		return nil, t.P, false, nil
	case clock == 3:
		return t, nil, false, nil
	case clock >= 0 || clock&3 == 3:
		return nil, nil, false, EINVAL
	}
	id, user := ^(clock >> 3), clock&3 == 1
	if clock&4 != 0 {
		th = t
		if id != 0 {
			th = t.P.k.Thread(id)
		}
		if th == nil || th.P != t.P {
			return nil, nil, false, EINVAL
		}
		return th, nil, user, nil
	}
	p = t.P
	if id != 0 {
		p = t.P.k.Process(id)
	}
	if p == nil {
		return nil, nil, false, EINVAL
	}
	return nil, p, user, nil
}

// cpuClockRead reads what cpuClockOf returned.
func cpuClockRead(th *Thread, p *Process, user bool) time.Duration {
	var c cpuTimes
	if th != nil {
		c = th.cpu.read()
	} else {
		c = p.cpuTimes()
	}
	if user {
		return c.user
	}
	return c.total()
}

// cpuSleep is clock_nanosleep on a CPU clock: it waits until the clock
// reaches d (abs) or has advanced by d. As on Linux, the caller's own
// thread clock is EINVAL (it would never advance while the thread sleeps),
// and a clock that stops for good (its thread or process ended) leaves the
// sleeper waiting until a signal.
func (t *Thread) cpuSleep(clock int, abs bool, d time.Duration, rem uint64) uint64 {
	th, p, user, err := t.cpuClockOf(clock)
	if err != nil || th == t {
		return errno(EINVAL)
	}
	now := cpuClockRead(th, p, user)
	end := d
	if !abs {
		end = now + d
	}
	if end <= now {
		return 0
	}
	fired := make(chan struct{})
	var once sync.Once
	fire := func(int) { once.Do(func() { close(fired) }) }
	var a *cpuAlarm
	if th != nil {
		a = th.threadCPUAlarm(user, fire)
	} else {
		a = p.processCPUAlarm(user, fire)
	}
	a.set(end-now, 0)
	defer a.stop()
	for {
		if err := t.Block(fired, -1); err == EINTR {
			break
		}
		select {
		case <-fired:
			return 0
		default: // spurious, see Block
		}
	}
	if rem != 0 && !abs {
		var b [16]byte
		left := max(end-cpuClockRead(th, p, user), 0)
		binary.LittleEndian.PutUint64(b[0:], uint64(left/time.Second))
		binary.LittleEndian.PutUint64(b[8:], uint64(left%time.Second))
		t.P.MM.CopyOut(rem, b[:])
	}
	return errno(EINTR)
}

// ---- ITIMER_VIRTUAL and ITIMER_PROF ----

const (
	ITIMER_REAL    = 0
	ITIMER_VIRTUAL = 1
	ITIMER_PROF    = 2
)

// cpuItimerLocked returns the alarm of ITIMER_VIRTUAL or ITIMER_PROF, made
// if create is set (else it may be nil). Called with p.mu held.
func (p *Process) cpuItimerLocked(which int, create bool) *cpuAlarm {
	a := &p.itimerVirt
	sig, user := SIGVTALRM, true
	if which == ITIMER_PROF {
		a, sig, user = &p.itimerProf, SIGPROF, false
	}
	if *a == nil && create {
		*a = p.processCPUAlarm(user, func(int) {
			si := SigInfo{Signo: sig, Code: SI_KERNEL}
			p.signalTo(si, p.runningThread(sig, user))
		})
	}
	return *a
}

// getItimer returns the value and interval of an interval timer.
func (p *Process) getItimer(which int) (value, interval time.Duration) {
	p.mu.Lock()
	if which == ITIMER_REAL {
		defer p.mu.Unlock()
		if p.itimer != nil {
			value = max(p.itimerNext-monotonicNow(), time.Microsecond)
		}
		return value, p.itimerIval
	}
	a := p.cpuItimerLocked(which, false)
	p.mu.Unlock()
	if a == nil {
		return 0, 0
	}
	return a.get()
}

// setItimer arms an interval timer.
func (p *Process) setItimer(which int, value, interval time.Duration) {
	p.mu.Lock()
	if which == ITIMER_REAL {
		p.armItimerLocked(value, interval)
		p.mu.Unlock()
		return
	}
	a := p.cpuItimerLocked(which, value > 0)
	p.mu.Unlock()
	if a != nil {
		a.set(value, interval)
	}
}

// stopCPUItimers runs at exit.
func (p *Process) stopCPUItimers() {
	p.mu.Lock()
	v, pr := p.itimerVirt, p.itimerProf
	p.mu.Unlock()
	for _, a := range []*cpuAlarm{v, pr} {
		if a != nil {
			a.stop()
		}
	}
}

func timevalBytes(b []byte, d time.Duration) {
	le := binary.LittleEndian
	le.PutUint64(b[0:], uint64(d/time.Second))
	le.PutUint64(b[8:], uint64(d%time.Second/time.Microsecond))
}

func (t *Thread) sysGetitimer(which int, cur uint64) uint64 {
	if which < ITIMER_REAL || which > ITIMER_PROF {
		return errno(EINVAL)
	}
	value, interval := t.P.getItimer(which)
	var b [32]byte
	timevalBytes(b[0:], interval)
	timevalBytes(b[16:], value)
	return errno(t.P.MM.CopyOut(cur, b[:]))
}

func (t *Thread) sysSetitimer(which int, newv, oldv uint64) uint64 {
	p := t.P
	if which < ITIMER_REAL || which > ITIMER_PROF {
		return errno(EINVAL)
	}
	var value, interval time.Duration
	if newv != 0 { // NULL disarms, a misfeature that Linux keeps
		var b [32]byte
		if err := p.MM.CopyIn(newv, b[:]); err != nil {
			return errno(EFAULT)
		}
		le := binary.LittleEndian
		tv := func(o int) (time.Duration, bool) {
			s, us := int64(le.Uint64(b[o:])), int64(le.Uint64(b[o+8:]))
			if s < 0 || us < 0 || us >= 1e6 {
				return 0, false
			}
			return time.Duration(s)*time.Second + time.Duration(us)*time.Microsecond, true
		}
		var ok1, ok2 bool
		interval, ok1 = tv(0)
		value, ok2 = tv(16)
		if !ok1 || !ok2 {
			return errno(EINVAL)
		}
	}
	if oldv != 0 {
		ov, oi := p.getItimer(which)
		var b [32]byte
		timevalBytes(b[0:], oi)
		timevalBytes(b[16:], ov)
		if err := p.MM.CopyOut(oldv, b[:]); err != nil {
			return errno(EFAULT)
		}
	}
	p.setItimer(which, value, interval)
	return 0
}
