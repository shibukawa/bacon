package kernel

import (
	"math"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestCPUClock(t *testing.T) {
	at := time.Now()
	c := cpuClock{mode: cpuUser, since: at}
	if got := c.at(at.Add(3 * time.Second)); got != (cpuTimes{user: 3 * time.Second}) {
		t.Errorf("a stretch in the guest is not counted until it ends: %v", got)
	}
	c = cpuClock{mode: cpuSys, since: at, spent: cpuTimes{user: time.Second}}
	if got := c.at(at.Add(time.Second)); got != (cpuTimes{user: time.Second, sys: time.Second}) {
		t.Errorf("system time: %v", got)
	}
	for _, m := range []cpuMode{cpuIdle, cpuReady} {
		c = cpuClock{mode: m, since: at}
		if got := c.at(at.Add(time.Hour)); got != (cpuTimes{}) {
			t.Errorf("mode %d: %v", m, got)
		}
		if c.runnable() != (m == cpuReady) {
			t.Errorf("mode %d: runnable %v", m, c.runnable())
		}
	}
	c = cpuClock{mode: cpuSys, since: at}
	c.enter(c.enter(cpuIdle))
	if c.mode != cpuSys || c.switches() != 1 {
		t.Errorf("after waiting once: mode %d, %d waits", c.mode, c.switches())
	}
}

// Processes and the container keep the time of what has ended.
func TestCPUTimesOfEnded(t *testing.T) {
	k := &Kernel{procs: map[int]*Process{}, threads: map[int]*Thread{}}
	parent := &Process{k: k, PID: 1, children: map[int]*Process{}}
	child := &Process{
		k: k, PID: 2, parent: parent,
		cpuGone: cpuTimes{user: time.Second, sys: time.Second}, cpuKids: cpuTimes{user: 5 * time.Second},
	}
	parent.children[2] = child
	k.procs[1], k.procs[2] = parent, child
	want := cpuTimes{user: time.Second, sys: time.Second}
	if got := k.cpuTimes(); got != want {
		t.Errorf("before: %v", got)
	}
	parent.collect(child)
	if got := k.cpuTimes(); got != want {
		t.Errorf("after: %v", got)
	}
	if got := parent.childTimes(); got != (cpuTimes{user: 6 * time.Second, sys: time.Second}) {
		t.Errorf("children: %v", got)
	}
}

func TestLoadAvg(t *testing.T) {
	at := time.Now()
	l := loadAvg{at: at}
	var got [3]float64
	for i := 1; i <= 12; i++ { // two busy threads for a minute
		d := time.Duration(i) * 5 * time.Second
		got = l.update(at.Add(d), 2*d)
	}
	for i, m := range []float64{1, 5, 15} {
		if want := 2 * (1 - math.Exp(-1/m)); math.Abs(got[i]-want) > 1e-6 {
			t.Errorf("load over %v min: %v, want %v", m, got[i], want)
		}
	}
	if again := l.update(at.Add(time.Minute+time.Millisecond), 2*time.Minute); again != got {
		t.Errorf("changed without time to measure: %v", again)
	}
}

func TestProcNetTCP(t *testing.T) {
	k := &Kernel{procs: map[int]*Process{}}
	k.Net = NewNetConfig()
	p := &Process{k: k, PID: 1, FDs: NewFDTable()}
	k.procs[1] = p
	add := func(fd int, family int, state sockState, local, remote string, ino uint64) *socket {
		s := &socket{k: k, family: family, typ: SOCK_STREAM, state: state, rx: &streamBuf{}}
		if local != "" {
			s.local.ap = netip.MustParseAddrPort(local)
		}
		if remote != "" {
			s.remote.ap = netip.MustParseAddrPort(remote)
		}
		s.ino.Store(ino)
		if fd >= 0 {
			p.FDs.InstallAt(fd, NewFile(s, nil, 0, ""), false)
		}
		return s
	}
	c := add(3, AF_INET, ssConnected, "10.89.0.2:80", "127.0.0.1:40000", 9)
	c.rx.data, c.cred[1] = make([]byte, 5), 33
	l := add(4, AF_INET, ssListening, "0.0.0.0:80", "", 8)
	l.backlog = []*socket{add(-1, AF_INET, ssConnected, "127.0.0.1:80", "127.0.0.1:40001", 0)}
	add(5, AF_INET6, ssListening, "[::]:80", "", 7)
	add(6, AF_INET, ssNew, "", "", 6)
	p.FDs.InstallAt(7, p.FDs.List()[3], false) // dup: still one socket

	lines := strings.Split(strings.TrimSpace(k.inetText(AF_INET, SOCK_STREAM)), "\n")
	var got []string
	for _, line := range lines[1:] {
		f := strings.Fields(line)
		got = append(got, strings.Join([]string{f[1], f[2], f[3], f[4], f[7], f[9]}, " "))
	}
	want := []string{
		"00000000:0050 00000000:0000 0A 00000000:00000001 0 8",
		"0100007F:0050 0100007F:9C41 01 00000000:00000000 0 0",
		"0200590A:0050 0100007F:9C40 01 00000000:00000005 33 9",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("tcp:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if s := k.inetText(AF_INET6, SOCK_STREAM); !strings.Contains(s, "0: 00000000000000000000000000000000:0050 00000000000000000000000000000000:0000 0A ") {
		t.Errorf("tcp6:\n%s", s)
	}
}

func TestSignalMasks(t *testing.T) {
	s := newSigHand()
	s.act[0].Handler = sigIgn  // SIGHUP
	s.act[14].Handler = 0x1234 // SIGTERM
	if ign, cgt := s.masks(); ign != 1 || cgt != 1<<14 {
		t.Errorf("ignored %x, caught %x", ign, cgt)
	}
}
