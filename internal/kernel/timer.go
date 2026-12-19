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
	lastOver int // the overrun of the last expiry (timer_getoverrun)
	armed    bool

	// On a CPU clock (cputimer.go): the alarm, and the thread or process
	// whose time it counts.
	cpu       *cpuAlarm
	cpuThread *Thread
	cpuProc   *Process
	cpuUser   bool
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
		for d < 0 {
			pt.overrun++
			pt.next += pt.interval
			d = pt.next - monotonicNow()
		}
		pt.timer = time.AfterFunc(d, pt.fire)
	} else {
		pt.armed = false
	}
	pt.deliverLocked()
}

// deliverLocked sends the signal of an expiry, unlocking pt.
func (pt *posixTimer) deliverLocked() {
	si := SigInfo{Signo: pt.signo, Code: SI_TIMER, TimerID: int32(pt.id), Overrun: int32(pt.overrun), Value: pt.value}
	pt.lastOver, pt.overrun = pt.overrun, 0
	notify, tid, p := pt.notify, pt.tid, pt.p
	pt.mu.Unlock()
	switch notify {
	case SIGEV_NONE:
	case SIGEV_THREAD_ID:
		if t := p.k.Thread(tid); t != nil && t.P == p {
			t.signalThread(si)
		}
	default:
		var prefer *Thread
		if pt.cpu != nil { // to who spent the time, see runningThread
			if prefer = pt.cpuThread; prefer == nil || !prefer.cpu.running(pt.cpuUser) {
				prefer = p.runningThread(si.Signo, pt.cpuUser)
			}
		}
		p.signalTo(si, prefer)
	}
}

// cpuFire is the expiry of a timer on a CPU clock.
func (pt *posixTimer) cpuFire(overrun int) {
	pt.mu.Lock()
	if !pt.armed {
		pt.mu.Unlock()
		return
	}
	if pt.interval == 0 {
		pt.armed = false
	}
	pt.overrun += overrun
	pt.deliverLocked()
}

// onCPU makes pt count the CPU time of th or p.
func (pt *posixTimer) onCPU(th *Thread, p *Process, user bool) {
	pt.cpuThread, pt.cpuProc, pt.cpuUser = th, p, user
	if th != nil {
		pt.cpu = th.threadCPUAlarm(user, pt.cpuFire)
	} else {
		pt.cpu = p.processCPUAlarm(user, pt.cpuFire)
	}
}

func (t *Thread) sysTimerCreate(clock int, sevp, idp uint64) uint64 {
	pt := &posixTimer{p: t.P, clock: clock, signo: SIGALRM, notify: SIGEV_SIGNAL}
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
	}
	switch clock {
	case 0, 1, 4, 5, 6, 7, 8, 9, 11:
	default:
		th, p, user, err := t.cpuClockOf(clock)
		if err != nil {
			return errno(err)
		}
		pt.onCPU(th, p, user)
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
	le.PutUint64(b[0:], uint64(pt.interval/time.Second))
	le.PutUint64(b[8:], uint64(pt.interval%time.Second))
	if pt.cpu != nil {
		if rem, _ := pt.cpu.get(); pt.armed && rem > 0 {
			le.PutUint64(b[16:], uint64(rem/time.Second))
			le.PutUint64(b[24:], uint64(rem%time.Second))
		}
	} else if pt.armed {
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
	var b [32]byte
	if err := t.P.MM.CopyIn(newv, b[:]); err != nil {
		return errno(EFAULT)
	}
	interval, value := readItimerspec(b[:])
	pt.mu.Lock()
	defer pt.mu.Unlock()
	if oldv != 0 {
		t.P.MM.CopyOut(oldv, pt.spec())
	}
	if pt.timer != nil {
		pt.timer.Stop()
		pt.timer = nil
	}
	pt.armed = false
	pt.interval = interval
	if pt.cpu != nil {
		if value > 0 && flags&1 != 0 { // TIMER_ABSTIME
			value = max(value-cpuClockRead(pt.cpuThread, pt.cpuProc, pt.cpuUser), 1)
		}
		pt.armed = value > 0
		pt.cpu.set(value, interval)
		return 0
	}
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
	pt.mu.Lock()
	pt.disarmLocked()
	pt.mu.Unlock()
	return 0
}

func (pt *posixTimer) disarmLocked() {
	pt.armed = false
	if pt.timer != nil {
		pt.timer.Stop()
	}
	if pt.cpu != nil {
		pt.cpu.stop()
	}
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
		pt.mu.Lock()
		pt.disarmLocked()
		pt.mu.Unlock()
	}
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
		return uint64(pt.lastOver), true
	case SYS_TIMER_DELETE:
		return t.sysTimerDelete(i(a0)), true
	}
	return 0, false
}
