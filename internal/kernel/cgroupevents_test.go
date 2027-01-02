package kernel

import "testing"

// cgroup.events is ready for POLLPRI after a change, until it is read.
func TestCgroupEventsPoll(t *testing.T) {
	k := &Kernel{}
	f := k.newCgroupEvents(nil)
	if r := f.Readiness(POLLPRI | POLLIN); r&POLLPRI != 0 {
		t.Fatal("POLLPRI before a change")
	}
	ch := make(chan struct{}, 1)
	f.Queue().SubscribeMask(ch, POLLPRI)
	defer f.Queue().Unsubscribe(ch)
	k.cgroupChanged()
	select {
	case <-ch:
	default:
		t.Error("not woken")
	}
	if r := f.Readiness(POLLPRI | POLLIN); r&POLLPRI == 0 {
		t.Fatal("no POLLPRI after a change")
	}
	f.get()
	if r := f.Readiness(POLLPRI | POLLIN); r&POLLPRI != 0 {
		t.Error("POLLPRI after it was read")
	}
}
