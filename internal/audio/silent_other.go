//go:build !windows

package audio

import (
	"sync"
	"time"
)

// Host is the host's audio system. Only Windows has a real one so far;
// elsewhere every stream runs on a silent clock: playback is discarded and
// recording returns silence, in real time, as Backend requires.
type Host struct {
	// Logf reports why a device cannot be used. Optional.
	Logf func(format string, args ...any)
}

// ShortName and LongName name the host's audio system in /proc/asound/cards.
const (
	ShortName = "no audio"
	LongName  = "no host audio"
)

var reportOnce sync.Once

func (h *Host) Play(p Player) Stream {
	return h.open(&silentStream{format: p.Format, lock: p.Lock, pull: p.Pull, tick: p.Tick})
}

func (h *Host) Record(r Recorder) Stream {
	return h.open(&silentStream{format: r.Format, lock: r.Lock, push: r.Push, tick: r.Tick})
}

func (h *Host) open(s *silentStream) Stream {
	if h.Logf != nil {
		reportOnce.Do(func() { h.Logf("audio: no host audio support on this OS yet; sound is discarded") })
	}
	s.kick, s.quit, s.done = make(chan struct{}, 1), make(chan struct{}), make(chan struct{})
	go s.run()
	return s
}

const (
	silentPeriod = 10 * time.Millisecond
	silentBuffer = 40 * time.Millisecond
)

// silentStream is a Stream without a device. Its fields are guarded by lock,
// like those of a real stream.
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

func (s *silentStream) Queued() int {
	if !s.running || s.queued == 0 {
		return s.queued
	}
	played := min(time.Since(s.updated), silentPeriod)
	return max(s.queued-int(played*time.Duration(s.format.Rate)/time.Second), 1)
}

func (s *silentStream) Close() {
	close(s.quit)
	<-s.done
}

func (s *silentStream) run() {
	defer close(s.done)
	ch := s.format.Channels
	frames := s.format.Rate * int(silentBuffer/time.Millisecond) / 1000
	buf := make([]float32, frames*ch)
	t := time.NewTicker(silentPeriod)
	defer t.Stop()
	last := time.Now()
	pad, frac := 0, time.Duration(0)
	for {
		select {
		case <-s.quit:
			return
		case <-t.C:
		case <-s.kick:
		}
		now := time.Now()
		elapsed := now.Sub(last)
		last = now
		s.lock.Lock()
		if s.flush {
			s.flush, pad = false, 0
		}
		if s.running {
			d := elapsed*time.Duration(s.format.Rate) + frac
			n := int(d / time.Second)
			frac = d % time.Second
			if s.push != nil {
				for n > 0 {
					k := min(n, frames)
					clear(buf[:k*ch])
					s.push(buf[:k*ch])
					n -= k
				}
			} else {
				pad = max(pad-n, 0)
				pad += s.pull(buf[:(frames-pad)*ch])
			}
		}
		s.queued, s.updated = pad, now
		s.lock.Unlock()
		if s.tick != nil {
			s.tick()
		}
	}
}
