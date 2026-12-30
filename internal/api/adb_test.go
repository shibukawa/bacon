package api

import (
	"net"
	"strconv"
	"testing"

	"github.com/shibukawa/bacon/internal/image"
)

func androidCtr() *Ctr {
	im := &image.Image{}
	im.Config.Config.Labels = map[string]string{"io.github.shibukawa.bacon.android": "17"}
	return &Ctr{ID: "a", Image: im}
}

func TestADBBinding(t *testing.T) {
	c := androidCtr()
	got := c.portBindings()["5555/tcp"]
	if len(got) != 1 || got[0].HostIP != "127.0.0.1" || got[0].HostPort != emulatorHostPort {
		t.Errorf("Android: %v", c.portBindings())
	}
	c.Host.PortBindings = map[string][]PortBinding{"5555/tcp": {{HostPort: "6000"}}}
	if got := c.portBindings()["5555/tcp"]; len(got) != 1 || got[0].HostPort != "6000" {
		t.Errorf("published by the user: %v", got)
	}
	c.Host.PortBindings = nil
	c.Config.Labels = map[string]string{LabelADB: "off"}
	if _, ok := c.portBindings()["5555/tcp"]; ok {
		t.Error("bacon.adb=off publishes adbd")
	}
	c.Config.Labels = nil
	c.Host.NetworkMode = "none"
	if len(c.portBindings()) != 0 {
		t.Error("without a network:", c.portBindings())
	}
	if other := (&Ctr{Image: &image.Image{}}); len(other.portBindings()) != 0 {
		t.Error("not Android:", other.portBindings())
	}
}

// The emulators' ports go in pairs; one whose console port is taken (an
// emulator of the SDK) or that a container claimed is skipped.
func TestEmulatorPort(t *testing.T) {
	d := &Daemon{ports: map[string]string{}}
	a, b := androidCtr(), androidCtr()
	b.ID = "b"
	first := func() int {
		for p := firstEmulatorADB; p <= lastEmulatorADB; p += 2 {
			if portFree("127.0.0.1:"+strconv.Itoa(p-1)) && portFree("127.0.0.1:"+strconv.Itoa(p)) {
				return p
			}
		}
		t.Skip("no emulator port is free here")
		return 0
	}()
	pa := map[uint16]string{adbPort: "127.0.0.1:" + emulatorHostPort}
	if err := d.claimPorts(a, pa, nil); err != nil {
		t.Fatal(err)
	}
	if pa[adbPort] != "127.0.0.1:"+strconv.Itoa(first) {
		t.Fatalf("first: %s, want %d", pa[adbPort], first)
	}
	// Another emulator holds the next pair's console port.
	console, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(first+1))
	if err != nil {
		t.Skip(err)
	}
	defer console.Close()
	pb := map[uint16]string{adbPort: "127.0.0.1:" + emulatorHostPort}
	if err := d.claimPorts(b, pb, nil); err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(pb[adbPort])
	if n, _ := strconv.Atoi(port); n <= first+2 || n%2 != 1 {
		t.Errorf("second: %s (the first is %d, %d is in use)", pb[adbPort], first, first+1)
	}
}
