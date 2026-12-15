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

// maxBursts is the same for the data that went through connections. A burst
// that is left out only makes the page show less.
const maxBursts = 500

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

// OnBursts sets who gets the data that went through TCP connections of the
// container, while Watch is called. f must not block.
func (s *Shim) OnBursts(f func([]kernel.Burst)) {
	s.mu.Lock()
	s.bursts = f
	s.mu.Unlock()
}

// pass sends what comes from ch in messages made by msg until it is closed.
func pass[T any](c *conn, ch <-chan T, msg func([]T) message) {
	for x := range ch {
		l := []T{x}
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
		if c.send(msg(l)) != nil {
			return
		}
		time.Sleep(sightPause)
	}
}
