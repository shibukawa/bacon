package kernel

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestGoldfishSensors talks to the sensors as the SDK's HAL does.
func TestGoldfishSensors(t *testing.T) {
	var rot atomic.Int32
	turned := make(chan chan struct{}, 4)
	ch := make(chan struct{})
	turned <- ch
	s := &gfSensors{
		rotation: func() int { return int(rot.Load()) },
		turned: func() <-chan struct{} {
			c := make(chan struct{})
			select {
			case c = <-turned:
			default:
			}
			return c
		},
	}
	guest, host := net.Pipe()
	defer guest.Close()
	go s.serve(bufio.NewReader(host), host)
	send := func(m string) {
		if _, err := fmt.Fprintf(guest, "%04x%s", len(m), m); err != nil {
			t.Fatal(err)
		}
	}
	guest.SetDeadline(time.Now().Add(5 * time.Second))
	send("time:123")
	send("list-sensors")
	r := bufio.NewReader(guest)
	recv := func() string {
		m, err := qemudRecv(r)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	if m := recv(); m != fmt.Sprint(gfSensorsMask) {
		t.Fatalf("list-sensors: %q", m)
	}
	until := func(prefix string) string {
		for {
			if m := recv(); strings.HasPrefix(m, prefix+":") {
				return m
			}
		}
	}
	if m := until("acceleration"); m != "acceleration:0:9.80665:0" {
		t.Errorf("upright: %q", m)
	}
	until("sync")
	rot.Store(1) // ROTATION_90: turned a quarter counterclockwise
	close(ch)
	// The turn: a quarter counterclockwise in gfTurnTime, then still.
	var between, spun bool
	for {
		m := recv()
		if strings.HasPrefix(m, "gyroscope:") && m != "gyroscope:0:0:0" {
			spun = spun || m == "gyroscope:0:0:5.23599" // π/2 in 0.3 s
		}
		if !strings.HasPrefix(m, "acceleration:") {
			continue
		}
		if m == "acceleration:9.80665:0:0" {
			break
		}
		between = true
	}
	if !between || !spun {
		t.Errorf("no turn: between %v, spun %v", between, spun)
	}
	if m := until("gyroscope"); m != "gyroscope:0:0:0" {
		t.Errorf("still turning: %q", m)
	}
}

// TestGoldfishSensorsListener is the HAL's second connection, which turns
// the sensors on and asks for no list.
func TestGoldfishSensorsListener(t *testing.T) {
	s := &gfSensors{rotation: func() int { return 0 }, turned: func() <-chan struct{} { return nil }}
	guest, host := net.Pipe()
	defer guest.Close()
	go s.serve(bufio.NewReader(host), host)
	guest.SetDeadline(time.Now().Add(5 * time.Second))
	for _, m := range []string{"time:123", "set-delay:200", "set:acceleration:1"} {
		fmt.Fprintf(guest, "%04x%s", len(m), m)
	}
	m, err := qemudRecv(guest)
	if err != nil || m != "acceleration:0:9.80665:0" {
		t.Fatalf("%q %v", m, err)
	}
}

func TestGfSensorValues(t *testing.T) {
	for r, want := range []string{
		"acceleration:0:9.80665:0", "acceleration:9.80665:0:0", "acceleration:0:-9.80665:0", "acceleration:-9.80665:0:0",
	} {
		if got := gfSensorValues(r)[0]; got != want {
			t.Errorf("rotation %d: %s, want %s", r, got, want)
		}
	}
	if got := gfSensorValues(1)[4]; got != "magnetic:5.9:0:-48.4" {
		t.Errorf("magnetic, turned: %s", got)
	}
	if got := gfMotion(45, -1)[:3]; got[0] != "acceleration:6.93435:6.93435:0" || got[2] != "gyroscope:0:0:-1" {
		t.Errorf("halfway, turning clockwise: %q", got)
	}
}

func TestVsockAddr(t *testing.T) {
	b := encodeVsockAddr(sockAddr{family: AF_VSOCK, cid: vmaddrCIDHost, port: qemuPipePort})
	sa, err := parseSockaddr(b)
	if err != nil || sa.family != AF_VSOCK || sa.cid != vmaddrCIDHost || sa.port != qemuPipePort {
		t.Fatalf("%+v %v", sa, err)
	}
	s := &socket{family: AF_VSOCK, typ: SOCK_STREAM}
	if r := bindVsock(s, sa); r != 0 || s.local.cid != vsockGuestCID || s.local.port != qemuPipePort {
		t.Fatalf("bind: %d %+v", int64(r), s.local)
	}
	if r := listenVsock(s); r != 0 || s.state != ssListening {
		t.Fatalf("listen: %d", int64(r))
	}
}

// TestQemuPipeMultiDisplay: the pipe of the emulator's other displays stays
// open and says nothing, until the guest closes it.
func TestQemuPipeMultiDisplay(t *testing.T) {
	k := &Kernel{}
	guest, host := net.Pipe()
	done := make(chan struct{})
	go func() { k.serveQemuPipe(host); close(done) }()
	guest.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := guest.Write([]byte("pipe:multidisplay\x00")); err != nil {
		t.Fatal(err)
	}
	guest.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if n, err := guest.Read(make([]byte, 1)); n != 0 || err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("read %d %v, want a timeout", n, err)
	}
	guest.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("still served after the guest closed it")
	}
	if l := k.UnsupportedList(); len(l) != 0 {
		t.Fatal(l)
	}
}
