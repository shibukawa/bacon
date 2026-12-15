package shim

import (
	"time"

	"github.com/shibukawa/bacon/internal/kernel"
)

// watchTime is how long a Watch lasts.
const watchTime = 5 * time.Second

// Sightings beyond one message of maxSights in sightPause are left out. The
// page cannot show that many, and the container must not wait.
const (
	maxSights  = 20
	sightPause = 20 * time.Millisecond
)

// OnSightings sets who gets the requests that arrive in the container with the
// ID of a trace, while Watch is called. f must not block.
func (s *Shim) OnSightings(f func([]kernel.Sighting)) {
	s.mu.Lock()
	s.sightings = f
	s.mu.Unlock()
}

// Watch makes the container look closer for some seconds, which takes a little
// time from its programs. Whoever is interested calls it every second.
func (s *Shim) Watch() { s.conn.send(message{Op: opWatch}) }

// passSightings sends what comes from ch until it is closed.
func passSightings(c *conn, ch <-chan kernel.Sighting) {
	for x := range ch {
		l := []kernel.Sighting{x}
		for more := true; more; {
			select {
			case x, ok := <-ch:
				if more = ok; ok {
					l = append(l, x)
				}
			default:
				more = false
			}
		}
		if c.send(message{Op: opSeen, Seen: l}) != nil {
			return
		}
		time.Sleep(sightPause)
	}
}
