package kernel

import (
	"testing"
	"time"
)

func TestUsageLog(t *testing.T) {
	k := &Kernel{}
	l := &k.usageLog
	const ms = int64(time.Millisecond)
	at := func(i int64) usageEntry {
		return usageEntry{1000*ms + i*10*ms, Used{i * 5 * ms, i * ms, i * 100, i * 10}}
	}
	for i := range int64(101) {
		l.add(at(i))
	}
	l.add(at(50)) // the clock was set back
	l.add(at(200))
	for name, x := range map[string]struct {
		start, end int64 // ms
		want       Used
		ok         bool
	}{
		"on entries":    {1100, 1200, Used{50 * ms, 10 * ms, 1000, 100}, true},
		"in between":    {1105, 1130, Used{12*ms + ms/2, 2*ms + ms/2, 250, 25}, true},
		"too short":     {1100, 1109, Used{}, false},
		"before":        {999, 1100, Used{}, false},
		"not watched":   {1900, 2500, Used{}, false},
		"in the future": {1900, 9000, Used{}, false},
	} {
		if got, ok := k.UsedIn(x.start*ms, x.end*ms); ok != x.ok || got != x.want {
			t.Errorf("%s: %+v %v, want %+v", name, got, ok, x.want)
		}
	}
	for i := range int64(20000) {
		l.add(at(300 + i))
	}
	if n := len(l.entries); n < 6000 || n > 7000 {
		t.Errorf("%d entries", n)
	}
}

func TestCPUFile(t *testing.T) {
	start := time.Now()
	c := cpuClock{mode: cpuFile, since: start}
	if got := c.at(start.Add(time.Second)); got != (cpuTimes{sys: time.Second, file: time.Second}) || got.total() != time.Second {
		t.Errorf("%+v", got)
	}
}
