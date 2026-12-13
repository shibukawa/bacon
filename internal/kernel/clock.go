package kernel

import (
	"math"
	"time"
)

// monotonicAfter is monotonicNow in d. Programs may wait for centuries.
func monotonicAfter(d time.Duration) time.Duration {
	if now := monotonicNow(); d < math.MaxInt64-now {
		return now + d
	}
	return math.MaxInt64
}

// The container's clocks. CLOCK_MONOTONIC and CLOCK_REALTIME come from
// k.clock (see clock_arm64.go, clock_amd64.go), which the vDSO reads too,
// so that time taken in the guest and in system calls agrees.

// monoNow returns CLOCK_MONOTONIC.
func (k *Kernel) monoNow() time.Duration { return time.Duration(k.clock.mono()) }

// realNow returns CLOCK_REALTIME as time since the epoch.
func (k *Kernel) realNow() time.Duration { return time.Duration(k.clock.real()) }

// clockNow returns the current value of an absolute timeout's clock:
// REALTIME for clock ids 0 and 5 (REALTIME_COARSE), else MONOTONIC.
func (k *Kernel) clockNow(clock int) time.Duration {
	if clock == 0 || clock == 5 {
		return k.realNow()
	}
	return k.monoNow()
}
