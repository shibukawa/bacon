package kernel

import (
	"encoding/binary"
	"sync"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

const (
	SIGEV_SIGNAL    = 0
	SIGEV_NONE      = 1
	SIGEV_THREAD    = 2
	SIGEV_THREAD_ID = 4
)

type posixTimer struct {
	mu       sync.Mutex
	id       int
	p        *Process
	clock    int
	signo    int
	notify   int
	tid      int
	value    uint64
	interval time.Duration
	next     time.Duration // monotonicNow
	timer    *time.Timer
	overrun  int
	armed    bool
	missed   int       // overruns of the last signal (timer_getoverrun)
	alarm    *cpuAlarm // of a CPU clock; then next, timer and armed are not used
}

type timerTable struct {
	mu     sync.Mutex
	timers map[int]*posixTimer
	next   int
}

func (p *Process) timerTab() *timerTable {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.timers == nil {
		p.timers = &timerTable{timers: map[int]*posixTimer{}}
	}
	return p.timers
}

func (pt *posixTimer) fire() {
	pt.mu.Lock()
	if !pt.armed {
		pt.mu.Unlock()
		return
	}
	if left := pt.next - monotonicNow(); left > 0 && pt.timer != nil { // see Thread.Block
		pt.timer.Reset(left)
		pt.mu.Unlock()
		return
	}
	if pt.interval > 0 {
		pt.next += pt.interval
		d := pt.next - monotonicNow()
		if d < 0 {
			// The periods missed, at once: with an interval of a few
			// nanoseconds, adding one at a time never catches up with the clock.
			n := -d/pt.interval + 1
			pt.overrun = int(min(int64(pt.overrun)+int64(n), 1<<31-1)) // DELAYTIMER_MAX
			pt.next += n * pt.interval
			d = pt.next - monotonicNow()
		}
		pt.timer = time.AfterFunc(d, pt.fire)
	} else {
		pt.armed = false
	}
	overrun := pt.overrun
	pt.overrun = 0
	pt.mu.Unlock()
	pt.expired(overrun)
}

// expired tells the process that the timer went off.
func (pt *posixTimer) expired(overrun int) {
	si := SigInfo{Signo: pt.signo, Code: SI_TIMER, TimerID: int32(pt.id), Overrun: int32(overrun), Value: pt.value}
	pt.mu.Lock()
	pt.missed = overrun
	notify, tid, p := pt.notify, pt.tid, pt.p
	pt.mu.Unlock()
	switch notify {
	case SIGEV_NONE:
	case SIGEV_THREAD_ID:
		if t := p.k.Thread(tid); t != nil && t.P == p {
			t.signalThread(si)
		}
	default:
		if pt.alarm != nil {
			p.signalBusy(si)
		} else {
			p.signal(si)
		}
	}
}

func (t *Thread) sysTimerCreate(clock int, sevp, idp uint64) uint64 {
	pt := &posixTimer{p: t.P, clock: clock, signo: SIGALRM, notify: SIGEV_SIGNAL}
	if a, ok, err := t.cpuClockOf(clock); err != nil {
		return errno(err)
	} else if ok {
		a.fire = pt.expired
		pt.alarm = a
	} else if clock > 11 || clock == 4 || clock == 5 || clock == 6 { // RAW and COARSE have no timers
		return errno(EINVAL)
	}
	if sevp != 0 {
		var b [24]byte
		if err := t.P.MM.CopyIn(sevp, b[:]); err != nil {
			return errno(EFAULT)
		}
		le := binary.LittleEndian
		pt.value = le.Uint64(b[0:])
		pt.signo = int(int32(le.Uint32(b[8:])))
		pt.notify = int(int32(le.Uint32(b[12:])))
		pt.tid = int(int32(le.Uint32(b[16:])))
		if pt.notify != SIGEV_NONE && (pt.signo < 1 || pt.signo > NSIG) {
			return errno(EINVAL)
		}
		if pt.notify == SIGEV_THREAD_ID {
			if o := t.P.k.Thread(pt.tid); o == nil || o.P != t.P {
				return errno(EINVAL)
			}
		}
	}
	tab := t.P.timerTab()
	tab.mu.Lock()
	id := tab.next
	tab.next++
	pt.id = id
	if sevp == 0 {
		pt.value = uint64(id)
	}
	tab.timers[id] = pt
	tab.mu.Unlock()
	var ob [4]byte
	binary.LittleEndian.PutUint32(ob[:], uint32(id))
	if err := t.P.MM.CopyOut(idp, ob[:]); err != nil {
		return errno(EFAULT)
	}
	return 0
}

func (t *Thread) lookupTimer(id int) *posixTimer {
	tab := t.P.timerTab()
	tab.mu.Lock()
	defer tab.mu.Unlock()
	return tab.timers[id]
}

func (pt *posixTimer) spec() []byte {
	b := make([]byte, 32)
	le := binary.LittleEndian
	if pt.alarm != nil {
		value, interval := pt.p.k.alarms.left(pt.alarm)
		for i, d := range []time.Duration{interval, value} {
			le.PutUint64(b[16*i:], uint64(d/time.Second))
			le.PutUint64(b[16*i+8:], uint64(d%time.Second))
		}
		return b
	}
	le.PutUint64(b[0:], uint64(pt.interval/time.Second))
	le.PutUint64(b[8:], uint64(pt.interval%time.Second))
	if pt.armed {
		rem := pt.next - monotonicNow()
		if rem <= 0 {
			rem = 1
		}
		le.PutUint64(b[16:], uint64(rem/time.Second))
		le.PutUint64(b[24:], uint64(rem%time.Second))
	}
	return b
}

func (t *Thread) sysTimerSettime(id, flags int, newv, oldv uint64) uint64 {
	pt := t.lookupTimer(id)
	if pt == nil {
		return errno(EINVAL)
	}
	if newv == 0 {
		return errno(EINVAL)
	}
	var b [32]byte
	if err := t.P.MM.CopyIn(newv, b[:]); err != nil {
		return errno(EFAULT)
	}
	if !validItimerspec(b[:]) {
		return errno(EINVAL)
	}
	interval, value := readItimerspec(b[:])
	var arm func()
	pt.mu.Lock()
	defer func() {
		pt.mu.Unlock()
		if arm != nil {
			arm()
		}
	}()
	if oldv != 0 {
		if err := t.P.MM.CopyOut(oldv, pt.spec()); err != nil {
			return errno(EFAULT) // Linux sets the timer first; here it stays as it was
		}
	}
	if pt.alarm != nil {
		s := &t.P.k.alarms
		if value <= 0 {
			s.disarm(pt.alarm)
			return 0
		}
		if flags&1 == 0 {
			value += pt.alarm.now()
		}
		// Not here: it may go off at once, which takes pt.mu.
		arm = func() { s.arm(pt.alarm, value, interval) }
		return 0
	}
	if pt.timer != nil {
		pt.timer.Stop()
		pt.timer = nil
	}
	pt.armed = false
	pt.interval = interval
	if value > 0 {
		if flags&1 != 0 { // TIMER_ABSTIME
			now := t.P.k.clockNow(pt.clock)
			value -= now
			if value < 0 {
				value = 0
			}
		}
		pt.armed = true
		pt.next = monotonicAfter(value)
		pt.timer = time.AfterFunc(value, pt.fire)
	}
	return 0
}

func (t *Thread) sysTimerGettime(id int, cur uint64) uint64 {
	pt := t.lookupTimer(id)
	if pt == nil {
		return errno(EINVAL)
	}
	pt.mu.Lock()
	b := pt.spec()
	pt.mu.Unlock()
	return errno(t.P.MM.CopyOut(cur, b))
}

func (t *Thread) sysTimerDelete(id int) uint64 {
	tab := t.P.timerTab()
	tab.mu.Lock()
	pt := tab.timers[id]
	delete(tab.timers, id)
	tab.mu.Unlock()
	if pt == nil {
		return errno(EINVAL)
	}
	pt.stop()
	return 0
}

// stopTimers runs at exec/exit.
func (p *Process) stopTimers() {
	p.mu.Lock()
	tab := p.timers
	p.timers = nil
	p.mu.Unlock()
	if tab == nil {
		return
	}
	tab.mu.Lock()
	defer tab.mu.Unlock()
	for _, pt := range tab.timers {
		pt.stop()
	}
}

func (pt *posixTimer) stop() {
	if pt.alarm != nil {
		pt.p.k.alarms.disarm(pt.alarm)
	}
	pt.mu.Lock()
	pt.armed = false
	if pt.timer != nil {
		pt.timer.Stop()
	}
	pt.mu.Unlock()
}

func (t *Thread) timerSyscall(nr, a0, a1, a2, a3 uint64) (uint64, bool) {
	i := func(v uint64) int { return int(int32(v)) }
	switch nr {
	case SYS_TIMER_CREATE:
		return t.sysTimerCreate(i(a0), a1, a2), true
	case SYS_TIMER_SETTIME:
		return t.sysTimerSettime(i(a0), i(a1), a2, a3), true
	case SYS_TIMER_GETTIME:
		return t.sysTimerGettime(i(a0), a1), true
	case SYS_TIMER_GETOVERRUN:
		pt := t.lookupTimer(i(a0))
		if pt == nil {
			return errno(EINVAL), true
		}
		pt.mu.Lock()
		defer pt.mu.Unlock()
		return uint64(pt.missed), true
	case SYS_TIMER_DELETE:
		return t.sysTimerDelete(i(a0)), true
	}
	return 0, false
}
