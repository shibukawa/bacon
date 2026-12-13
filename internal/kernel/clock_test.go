package kernel

import (
	"math"
	"testing"
	"time"
)

// TestClockResolution checks that short times can be measured.
func TestClockResolution(t *testing.T) {
	for name, now := range map[string]func() int64{
		"monotonic": func() int64 { return int64(monotonicNow()) },
		"wall":      preciseNow,
	} {
		best, last := int64(1<<62), now()
		for range 10000 {
			v := now()
			if v < last && name == "monotonic" {
				t.Fatalf("%s went back by %d ns", name, last-v)
			}
			if v > last {
				best = min(best, v-last)
			}
			last = v
		}
		if best > 20_000 {
			t.Errorf("%s clock moves in steps of %d ns", name, best)
		}
	}
	if d := time.Duration(preciseNow() - time.Now().UnixNano()).Abs(); d > 20*time.Millisecond {
		t.Errorf("the wall clock is off by %v", d)
	}
}

func TestDeadline(t *testing.T) {
	if d := deadlineFrom(math.MaxInt64).remaining(); d < 200*365*24*time.Hour {
		t.Errorf("the longest wait ends in %v", d)
	}
	if d := deadlineFrom(-1).remaining(); d != -1 {
		t.Errorf("no timeout: %v", d)
	}
	if d := deadlineFrom(time.Second).remaining(); d <= 0 || d > time.Second {
		t.Errorf("one second: %v", d)
	}
	if d := deadlineFrom(0).remaining(); d != 0 {
		t.Errorf("expired: %v", d)
	}
}
