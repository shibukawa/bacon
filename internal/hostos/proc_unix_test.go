//go:build darwin || linux

package hostos

import (
	"os"
	"testing"
)

func TestProcessStartTime(t *testing.T) {
	a := ProcessStartTime(uint32(os.Getpid()))
	if a == 0 || ProcessStartTime(uint32(os.Getpid())) != a {
		t.Fatalf("own start time %d", a)
	}
	if ProcessStartTime(1) == 0 {
		t.Error("no start time for launchd/init")
	}
	if s := ProcessStartTime(99999999); s != 0 {
		t.Errorf("start time %d of a process that does not exist", s)
	}
}
