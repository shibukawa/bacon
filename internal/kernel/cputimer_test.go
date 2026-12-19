package kernel

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeCPU is a CPU clock that runs while on is set, at speed seconds per
// second.
type fakeCPU struct {
	mu    sync.Mutex
	on    bool
	speed int
	at    time.Time
	spent time.Duration
}

func (c *fakeCPU) read() (time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if c.on {
		c.spent += now.Sub(c.at) * time.Duration(c.speed)
	}
	c.at = now
	return c.spent, true
}

func (c *fakeCPU) set(on bool) {
	c.read()
	c.mu.Lock()
	c.on = on
	c.mu.Unlock()
}

func TestCPUAlarm(t *testing.T) {
	for _, speed := range []int{1, 4} {
		c := &fakeCPU{speed: speed, at: time.Now()}
		var fired, overruns atomic.Int32
		a := &cpuAlarm{clock: c.read, par: func() int { return speed }, fire: func(o int) {
			fired.Add(1)
			overruns.Add(int32(o))
		}}
		a.set(20*time.Millisecond, 20*time.Millisecond)
		// Idle: the clock stands still, nothing fires.
		time.Sleep(100 * time.Millisecond)
		if n := fired.Load(); n != 0 {
			t.Fatalf("speed %d: fired %d times while idle", speed, n)
		}
		if left, ival := a.get(); left != 20*time.Millisecond || ival != 20*time.Millisecond {
			t.Errorf("speed %d: idle, left %v, interval %v", speed, left, ival)
		}
		// Busy for 200 ms: 200*speed ms of CPU time, one expiry for 20 ms.
		c.set(true)
		time.Sleep(200 * time.Millisecond)
		c.set(false)
		time.Sleep(20 * time.Millisecond)
		want := int32(10 * speed)
		if n := fired.Load() + overruns.Load(); n < want*6/10 || n > want*14/10 {
			t.Errorf("speed %d: %d expiries (%d overruns), want about %d", speed, fired.Load(), overruns.Load(), want)
		}
		a.stop()
		n := fired.Load()
		c.set(true)
		time.Sleep(60 * time.Millisecond)
		if fired.Load() != n {
			t.Errorf("speed %d: fired after stop", speed)
		}
		if left, _ := a.get(); left != 0 {
			t.Errorf("speed %d: left %v after stop", speed, left)
		}
	}
}
