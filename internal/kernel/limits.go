package kernel

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// Limits are the resources that a container may use (docker run --memory,
// --cpus, --pids-limit). Programs see them in /sys/fs/cgroup.
type Limits struct {
	Memory    uint64 // bytes; 0: no limit
	CPUQuota  int64  // microseconds of CPU time per CPUPeriod; 0: no limit
	CPUPeriod int64  // microseconds; 0: 100 ms
	Pids      int64  // processes and threads; 0: no limit
	Cpus      uint64 // the CPUs that it may use (--cpuset-cpus), a mask; 0: all
}

// cpuset is the mask of the CPUs that the container may use.
func (k *Kernel) cpuset() uint64 {
	all := allCPUs()
	if c := k.limits().Cpus & all; c != 0 {
		return c
	}
	return all
}

// period is CPUPeriod or its default.
func (l Limits) period() int64 {
	if l.CPUPeriod > 0 {
		return l.CPUPeriod
	}
	return int64(throttlePeriod / time.Microsecond)
}

// NanoCPUs is how many processors the container may use, in billionths, or 0
// for all of them.
func (l Limits) NanoCPUs() int64 {
	return int64(float64(l.CPUQuota) / float64(l.period()) * 1e9)
}

func (k *Kernel) limits() Limits {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.Limits
}

// mayAddTask reports whether one more process or thread is within the limit.
func (k *Kernel) mayAddTask() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.Limits.Pids <= 0 || int64(len(k.threads)) < k.Limits.Pids {
		return true
	}
	k.pidsMax++
	return false
}

// maxUint64 is the highest value seen.
type maxUint64 struct{ atomic.Uint64 }

func (m *maxUint64) raise(v uint64) {
	for {
		old := m.Load()
		if v <= old || m.CompareAndSwap(old, v) {
			return
		}
	}
}

// ---- --cpus ----
//
// As with the CFS bandwidth control of Linux, the container may use a quota
// of CPU time in each period. When it has, its threads wait outside of the
// guest for the rest of the period. An alarm on the CPU time of the container
// tells when; an idle container costs nothing.

// throttlePeriod is the period that the quota is enforced in, whatever
// Limits.CPUPeriod says.
const throttlePeriod = 100 * time.Millisecond

type throttle struct {
	gate atomic.Pointer[chan struct{}] // closed when the threads may go on; nil: open

	mu     sync.Mutex
	alarm  *cpuAlarm
	start  time.Time // of the period
	closed time.Time // when the gate was closed

	periods, times uint64
	waited         time.Duration
}

func (th *throttle) stat() (periods, times uint64, waited time.Duration) {
	th.mu.Lock()
	defer th.mu.Unlock()
	return th.periods, th.times, th.waited
}

func (th *throttle) on() bool {
	th.mu.Lock()
	defer th.mu.Unlock()
	return th.alarm != nil
}

// cpuQuota is the CPU time that the container has in a period.
func (k *Kernel) cpuQuota() time.Duration {
	return max(time.Duration(k.limits().NanoCPUs()/int64(time.Second/throttlePeriod)), time.Millisecond)
}

// limitCPUs enforces Limits.CPUQuota, if that is less than there is, or stops
// to.
func (k *Kernel) limitCPUs() {
	n := k.limits().NanoCPUs()
	th := &k.throttle
	th.mu.Lock()
	defer th.mu.Unlock()
	if n <= 0 || n >= int64(runtime.NumCPU())*1e9 {
		if th.alarm != nil {
			k.alarms.disarm(th.alarm)
			th.alarm = nil
		}
		return
	}
	if th.alarm != nil {
		return // the next period has the new quota
	}
	th.alarm = &cpuAlarm{k: k, fire: func(int) { k.quotaUsed() }}
	th.start = time.Now()
	go k.alarms.arm(th.alarm, k.cpuTimes().total()+k.cpuQuota(), 0)
}

// quotaUsed runs when the container has used the quota since th.start.
func (k *Kernel) quotaUsed() {
	th := &k.throttle
	now := time.Now()
	th.mu.Lock()
	a := th.alarm
	if a == nil { // not limited any more
		th.mu.Unlock()
		return
	}
	th.periods += uint64(now.Sub(th.start)/throttlePeriod) + 1
	rest := throttlePeriod - now.Sub(th.start)
	if rest <= 0 {
		// It took longer than a period: within the limit.
		th.start = now
		th.mu.Unlock()
		k.alarms.arm(a, k.cpuTimes().total()+k.cpuQuota(), 0)
		return
	}
	th.times++
	th.closed = now
	ch := make(chan struct{})
	th.gate.Store(&ch)
	th.mu.Unlock()
	k.mu.Lock()
	for _, t := range k.threads {
		if t.inGuest.Load() && t.vcpu != nil {
			t.vcpu.Cancel()
		}
	}
	k.mu.Unlock()
	time.AfterFunc(rest, func() {
		th.mu.Lock()
		th.start = time.Now()
		th.waited += th.start.Sub(th.closed)
		th.gate.Store(nil)
		on := th.alarm == a
		th.mu.Unlock()
		close(ch)
		if on {
			k.alarms.arm(a, k.cpuTimes().total()+k.cpuQuota(), 0)
		}
	})
}

// throttled waits until the container may use the processor again, or
// something happened to the thread that its loop looks at.
func (t *Thread) throttled() error {
	g := t.P.k.throttle.gate.Load()
	if g == nil {
		return nil
	}
	defer t.cpu.enter(t.cpu.enter(cpuIdle))
	if err := t.vcpu.Park(); err != nil {
		t.fatal(err)
		return err
	}
	select {
	case <-*g:
	case <-t.wake:
	}
	return t.unpark(nil)
}
