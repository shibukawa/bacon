package api

import (
	"reflect"
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/image"
)

func TestParseFilters(t *testing.T) {
	want := map[string][]string{"label": {"a=b"}}
	for _, s := range []string{`{"label":["a=b"]}`, `{"label":{"a=b":true}}`, `{"label":{"a=b":true,"c":false}}`} {
		if got, err := parseFilters(s); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v %v", s, got, err)
		}
	}
	if _, err := parseFilters(`{"label":1}`); err == nil {
		t.Error("no error")
	}
}

func TestNextExit(t *testing.T) {
	c := &Ctr{exitCh: make(chan struct{})}
	ch := c.nextExitLocked()
	if ch != c.nextExitLocked() {
		t.Error("waiters of one run got different channels")
	}
	close(ch)
	if ch == c.nextExitLocked() {
		t.Error("the next run uses a closed channel")
	}
}

func TestClaimPorts(t *testing.T) {
	d := &Daemon{ports: map[string]string{}}
	a, b := &Ctr{ID: "a"}, &Ctr{ID: "b"}
	web := map[uint16]string{80: "127.0.0.1:8080", 443: "127.0.0.1:0"}
	dns := map[uint16]string{53: "127.0.0.1:8080"}
	if err := d.claimPorts(a, web, dns); err != nil {
		t.Fatal(err)
	}
	if err := d.claimPorts(b, map[uint16]string{80: "127.0.0.1:8081", 81: "127.0.0.1:8080"}, nil); err == nil {
		t.Error("port used twice")
	}
	if err := d.claimPorts(b, nil, dns); err == nil {
		t.Error("UDP port used twice")
	}
	d.releasePorts(a)
	if len(d.ports) != 0 {
		t.Error("left:", d.ports)
	}
	// A TCP port and a UDP port with the same number are two ports.
	if err := d.claimPorts(b, web, nil); err != nil {
		t.Error(err)
	}
	if err := d.claimPorts(a, nil, dns); err != nil {
		t.Error(err)
	}
	// Port 0 gets a free port when the container starts, as in Docker.
	zero := map[uint16]string{80: "127.0.0.1:0"}
	if err := d.claimPorts(a, zero, nil); err != nil {
		t.Fatal(err)
	}
	if strings.HasSuffix(zero[80], ":0") || d.ports[zero[80]] != "a" {
		t.Errorf("port 0 became %q: %v", zero[80], d.ports)
	}
	zeroUDP := map[uint16]string{5353: "127.0.0.1:0"}
	if err := d.claimPorts(a, nil, zeroUDP); err != nil {
		t.Fatal(err)
	}
	if strings.HasSuffix(zeroUDP[5353], ":0") || d.ports[zeroUDP[5353]+"/udp"] != "a" {
		t.Errorf("UDP port 0 became %q: %v", zeroUDP[5353], d.ports)
	}
}

func TestContainerLabelFilter(t *testing.T) {
	c := &Ctr{d: &Daemon{}, Name: "web", Image: &image.Image{}, Config: ContainerConfig{Labels: map[string]string{"project": "a", "service": "web"}}}
	for _, tc := range []struct {
		f    map[string][]string
		want bool
	}{
		{map[string][]string{"label": {"project=a", "service"}}, true},
		{map[string][]string{"label": {"project=a", "service=db"}}, false}, // all must match
		{map[string][]string{"status": {"exited", "running"}}, true},       // one must match
		{map[string][]string{"status": {"exited"}}, false},
	} {
		pf, err := (&Daemon{}).parsePsFilter(tc.f)
		if err != nil {
			t.Fatal(err)
		}
		if got := pf.match(c, "running"); got != tc.want {
			t.Errorf("%v: %v", tc.f, got)
		}
	}
}

// matchFilters applies the filters of docker ps to one container.
func matchFilters(c *Ctr, state string, f map[string][]string) bool {
	pf, err := (&Daemon{}).parsePsFilter(f)
	return err == nil && pf.match(c, state)
}
