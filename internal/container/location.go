package container

// The host's location for a container's kernel (kernel.Kernel.HostLocation,
// Android's GNSS). A container's process does not ask the host itself: on
// Windows, Windows.Devices.Geolocation answers a restricted token (package
// lockdown) with "not allowed", or not at all. bacon serve asks (hwsensor)
// and sends each fix, as a line of JSON, through a connection that the
// container opens to it (shim.DialLocation), as long as that stays open.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path"
	"sync"

	"github.com/shibukawa/hwsensor/location"
)

// IsLocationDevice reports whether a --device path asks for the host's
// location.
func IsLocationDevice(p string) bool {
	switch path.Clean(p) {
	case "/dev/gnss0", "/dev/gnss1":
		return true
	}
	return false
}

// locationLine is what the server sends: a fix, or why there is none.
type locationLine struct {
	Fix *location.Fix `json:",omitempty"`
	Err string        `json:",omitempty"`
}

// ServeLocation sends the host's fixes to c until c is closed, or the host's
// error if it gives none.
func ServeLocation(c net.Conn) {
	defer c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		io.Copy(io.Discard, c) // the container says nothing; its end closes
		cancel()
	}()
	var mu sync.Mutex
	enc := json.NewEncoder(c)
	err := location.Watch(ctx, func(f location.Fix) {
		mu.Lock()
		defer mu.Unlock()
		if enc.Encode(locationLine{Fix: &f}) != nil {
			cancel()
		}
	})
	if err != nil && ctx.Err() == nil {
		mu.Lock()
		enc.Encode(locationLine{Err: err.Error()})
		mu.Unlock()
	}
}

// dialLocation returns a kernel.Kernel.HostLocation that asks the server
// through dial.
func dialLocation(dial func(net.Conn)) func(context.Context, func(location.Fix)) error {
	return func(ctx context.Context, f func(location.Fix)) error {
		mine, theirs := net.Pipe()
		defer mine.Close()
		go dial(theirs)
		stop := context.AfterFunc(ctx, func() { mine.Close() })
		defer stop()
		dec := json.NewDecoder(mine)
		for {
			var l locationLine
			if err := dec.Decode(&l); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return fmt.Errorf("location: from bacon serve: %w", err)
			}
			if l.Err != "" {
				return errors.New(l.Err)
			}
			if l.Fix != nil {
				f(*l.Fix)
			}
		}
	}
}
