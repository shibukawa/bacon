package container

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/shibukawa/hwsensor/location"
)

// The kernel's side of ServeLocation: fixes until the server's error, and
// the end of the connection with its context.
func TestDialLocation(t *testing.T) {
	at := time.Date(2026, 12, 26, 1, 2, 3, 0, time.UTC)
	dial := func(c net.Conn) {
		defer c.Close()
		enc := json.NewEncoder(c)
		enc.Encode(locationLine{Fix: &location.Fix{Latitude: 35.5, Longitude: 139.5, Accuracy: 20, Time: at}})
		enc.Encode(locationLine{Err: "location: not allowed"})
	}
	var got []location.Fix
	err := dialLocation(dial)(context.Background(), func(f location.Fix) { got = append(got, f) })
	if err == nil || err.Error() != "location: not allowed" {
		t.Errorf("error %v", err)
	}
	if len(got) != 1 || got[0].Latitude != 35.5 || got[0].Longitude != 139.5 || !got[0].Time.Equal(at) {
		t.Errorf("fixes %+v", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	quiet := func(c net.Conn) { // a host that gives nothing yet
		var b [1]byte
		c.Read(b[:])
		c.Close()
	}
	done := make(chan error, 1)
	go func() { done <- dialLocation(quiet)(ctx, func(location.Fix) {}) }()
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Errorf("after cancel: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("does not end with its context")
	}
	if !IsLocationDevice("/dev/gnss0") || !IsLocationDevice("/dev/gnss1/") || IsLocationDevice("/dev/gnss2") {
		t.Error("IsLocationDevice")
	}
}
