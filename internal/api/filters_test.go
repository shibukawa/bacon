//go:build windows

package api

import (
	"reflect"
	"testing"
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
	if err := d.claimPorts(a, web); err != nil {
		t.Fatal(err)
	}
	if err := d.claimPorts(b, map[uint16]string{80: "127.0.0.1:8081", 81: "127.0.0.1:8080"}); err == nil {
		t.Error("port used twice")
	}
	d.releasePorts(a)
	if len(d.ports) != 0 {
		t.Error("left:", d.ports)
	}
	if err := d.claimPorts(b, web); err != nil {
		t.Error(err)
	}
}
