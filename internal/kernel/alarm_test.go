package kernel

import (
	"testing"
	"time"
)

func TestAlarmSeconds(t *testing.T) {
	for d, want := range map[time.Duration]uint64{
		0: 0, time.Microsecond: 1, 400 * time.Millisecond: 1, time.Second: 1,
		1499 * time.Millisecond: 1, 1500 * time.Millisecond: 2, 9999 * time.Millisecond: 10,
	} {
		if got := alarmSeconds(d); got != want {
			t.Errorf("%v: %d, want %d", d, got, want)
		}
	}
}
