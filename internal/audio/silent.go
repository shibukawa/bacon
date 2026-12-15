package audio

import (
	"sync"
	"time"
)

const (
	silentPeriod = 10 * time.Millisecond
	silentBuffer = 40 * time.Millisecond
)

// silentClock moves sound in real time where there is no device: what is
// played is discarded, and silence is recorded.
type silentClock struct {
	rate, ch, frames int
	buf              []float32
	last             time.Time
	pad              int // frames "in the device"
	frac             time.Duration
}

func newSilentClock(f Format) *silentClock {
	frames := f.Rate * int(silentBuffer/time.Millisecond) / 1000
	return &silentClock{rate: f.Rate, ch: f.Channels, frames: frames,
		buf: make([]float32, frames*f.Channels), last: time.Now()}
}

// step moves the sound of the time since the last step and returns how many
// frames are "in the device". Called with the stream's lock held; push is
// nil for playback.
func (c *silentClock) step(running bool, flush *bool, pull func([]float32) int, push func([]float32)) int {
	now := time.Now()
	elapsed := now.Sub(c.last)
	c.last = now
	if *flush {
		*flush, c.pad = false, 0
	}
	if !running {
		return c.pad
	}
	d := elapsed*time.Duration(c.rate) + c.frac
	n := int(d / time.Second)
	c.frac = d % time.Second
	if push != nil {
		for n > 0 {
			k := min(n, c.frames)
			clear(c.buf[:k*c.ch])
			push(c.buf[:k*c.ch])
			n -= k
		}
		return 0
	}
	c.pad = max(c.pad-n, 0)
	c.pad += pull(c.buf[:(c.frames-c.pad)*c.ch])
	return c.pad
}

// silentStream is a Stream without a device. A stream with a device embeds
// it: for what both have, and for the time without the device. The fields
// after tick are guarded by lock.
type silentStream struct {
	format Format
	lock   sync.Locker
	pull   func([]float32) int
	push   func([]float32)
	tick   func()

	running, flush bool
	queued         int // frames "in the device" at updated
	updated        time.Time

	kick, quit, done chan struct{}
}

func openSilent(s *silentStream) Stream {
	s.init()
	go func() {
		defer close(s.done)
		s.silence(time.Time{})
	}()
	return s
}

func (s *silentStream) init() {
	s.kick, s.quit, s.done = make(chan struct{}, 1), make(chan struct{}), make(chan struct{})
}

func (s *silentStream) wake() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func (s *silentStream) Start() {
	if !s.running {
		s.running, s.updated = true, time.Now()
		s.wake()
	}
}

func (s *silentStream) Stop() {
	if s.running {
		s.queued = s.Queued()
		s.running = false
		s.wake()
	}
}

func (s *silentStream) Flush() {
	s.flush, s.queued = true, 0
	s.wake()
}

func (s *silentStream) Latency() int { return 0 }

func (s *silentStream) Queued() int { return estimate(s.running, s.queued, s.updated, s.format.Rate) }

// estimate interpolates the frames in a device between two of its periods.
func estimate(running bool, queued int, updated time.Time, rate int) int {
	if !running || queued == 0 {
		return queued
	}
	played := min(time.Since(updated), silentPeriod)
	return max(queued-int(played*time.Duration(rate)/time.Second), 1)
}

func (s *silentStream) Close() {
	close(s.quit)
	<-s.done
}

func (s *silentStream) setQueued(n int) { s.queued, s.updated = n, time.Now() }

func (s *silentStream) quitting() bool {
	select {
	case <-s.quit:
		return true
	default:
		return false
	}
}

// silence moves the sound on the silent clock until the stream is closed, or
// until end if that is set.
func (s *silentStream) silence(end time.Time) {
	c := newSilentClock(s.format)
	t := time.NewTicker(silentPeriod)
	defer t.Stop()
	for end.IsZero() || time.Now().Before(end) {
		select {
		case <-s.quit:
			return
		case <-t.C:
		case <-s.kick:
		}
		s.lock.Lock()
		s.setQueued(c.step(s.running, &s.flush, s.pull, s.push))
		s.lock.Unlock()
		if s.tick != nil {
			s.tick()
		}
	}
}
