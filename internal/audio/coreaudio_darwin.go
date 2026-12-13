package audio

/*
#cgo LDFLAGS: -framework AudioToolbox -framework CoreAudio -framework CoreFoundation -framework AVFoundation -framework Foundation
#include "coreaudio_darwin.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"sync"
	"time"
	"unsafe"
)

// Host is the macOS audio system (Core Audio). Every stream has a goroutine of
// its own, follows the default device and falls back to a silent clock while
// there is none. Core Audio converts rates and channel layouts.
//
// Recording what the host plays (Loopback) is not done yet: it needs a
// process tap (macOS 14.2) and returns silence.
type Host struct {
	// Logf reports why a device cannot be used. Optional.
	Logf func(format string, args ...any)
}

// SystemName names the host's audio devices ("macOS output"); ShortName
// and LongName name its audio system in /proc/asound/cards.
const (
	SystemName = "macOS"
	ShortName  = "macOS audio"
	LongName   = "macOS audio (Core Audio)"
)

// bufferTime is how much sound is handed to Core Audio ahead of time; the
// stream looks at it every period.
const (
	bufferTime = 40 * time.Millisecond
	period     = 10 * time.Millisecond
)

// reopenCheck is how often a stream looks for a new default device, and for
// one that stopped.
const reopenCheck = time.Second

var (
	initOnce     sync.Once
	loopbackOnce sync.Once
	askOnce      sync.Once
)

// Values of micAccess.
const (
	micUndecided = 0
	micAllowed   = 3
)

func micAccess() int { return int(C.tct_mic_access()) }

type stream struct {
	host    *Host
	format  Format
	lock    sync.Locker
	capture bool
	pull    func([]float32) int
	push    func([]float32)
	tick    func()

	mask uint32
	perm []int // nil if the channel order needs no change

	kick, quit, done chan struct{}

	// Guarded by lock.
	running   bool
	flush     bool
	queued    int // frames in the device at updated
	updated   time.Time
	latency   int
	lastError string
}

func (h *Host) Play(p Player) Stream {
	return h.open(&stream{host: h, format: p.Format, lock: p.Lock, pull: p.Pull, tick: p.Tick})
}

func (h *Host) Record(r Recorder) Stream {
	if r.Loopback {
		if h.Logf != nil {
			loopbackOnce.Do(func() {
				h.Logf("audio: recording what the host plays is not supported on macOS yet; recording silence")
			})
		}
		return openSilent(&silentStream{format: r.Format, lock: r.Lock, push: r.Push, tick: r.Tick})
	}
	return h.open(&stream{host: h, format: r.Format, lock: r.Lock, push: r.Push, tick: r.Tick, capture: true})
}

func (h *Host) open(s *stream) Stream {
	initOnce.Do(func() { C.tct_audio_init() })
	s.mask, s.perm = s.format.order()
	if identity(s.perm) {
		s.perm = nil
	} else if s.capture {
		s.perm = inverse(s.perm)
	}
	s.kick, s.quit, s.done = make(chan struct{}, 1), make(chan struct{}), make(chan struct{})
	go s.run()
	return s
}

func (s *stream) wake() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func (s *stream) Start() {
	if !s.running {
		s.running, s.updated = true, time.Now()
		s.wake()
	}
}

func (s *stream) Stop() {
	if s.running {
		s.queued = s.Queued()
		s.running = false
		s.wake()
	}
}

func (s *stream) Flush() {
	s.flush, s.queued = true, 0
	s.wake()
}

func (s *stream) Latency() int { return s.latency }

func (s *stream) Queued() int { return estimate(s.running, s.queued, s.updated, s.format.Rate) }

func (s *stream) Close() {
	close(s.quit)
	<-s.done
}

func (s *stream) setQueued(n int) { s.queued, s.updated = n, time.Now() }

func (s *stream) quitting() bool {
	select {
	case <-s.quit:
		return true
	default:
		return false
	}
}

// run uses the default device until that fails or changes, and the silent
// clock while there is none.
func (s *stream) run() {
	defer close(s.done)
	for !s.quitting() {
		d, err := s.openDevice()
		if err != nil {
			s.report(err)
			s.silentClock()
			continue
		}
		err = d.run()
		d.close()
		s.lock.Lock()
		s.setQueued(0)
		s.lock.Unlock()
		if err != nil {
			s.report(err)
		}
	}
}

// report logs an error once until a different one occurs.
func (s *stream) report(err error) {
	if msg := err.Error(); msg != s.lastError && s.host.Logf != nil {
		s.lastError = msg
		kind := "output"
		if s.capture {
			kind = "input"
		}
		s.host.Logf("audio %s: %s", kind, msg)
	}
}

// osStatus is a Core Audio error. Many are four characters.
type osStatus int32

func (e osStatus) Error() string {
	b := []byte{byte(e >> 24), byte(e >> 16), byte(e >> 8), byte(e)}
	for _, c := range b {
		if c < ' ' || c > '~' {
			return fmt.Sprintf("OSStatus %d", int32(e))
		}
	}
	return fmt.Sprintf("OSStatus '%s'", b)
}

func status(st C.OSStatus) error {
	if st != 0 {
		return osStatus(st)
	}
	return nil
}

type device struct {
	s         *stream
	a         *C.tct_audio
	id        C.AudioObjectID
	frames    int // what is handed over ahead of time
	buf, perm []float32
	started   bool
	startedAt time.Time
	calls     C.uint64_t
}

func (s *stream) openDevice() (*device, error) {
	ch := s.format.Channels
	d := &device{s: s, id: C.tct_default_device(boolInt(s.capture))}
	if d.id == C.kAudioObjectUnknown {
		return nil, errors.New("no default device")
	}
	if s.capture {
		switch micAccess() {
		case micAllowed:
		case micUndecided:
			askOnce.Do(func() { C.tct_mic_request() })
			return nil, errors.New("waiting for the permission to use the microphone")
		default:
			return nil, errors.New("macOS denies access to the microphone (System Settings > Privacy & Security > Microphone)")
		}
	}
	d.frames = s.format.Rate * int(bufferTime/time.Millisecond) / 1000
	// The ring holds more than is handed over, so that the callback may still
	// read what a flush dropped while new sound comes in.
	d.a = C.tct_audio_new(C.uint32_t(ch), C.uint32_t(4*d.frames))
	var lat C.double
	var st C.OSStatus
	if s.capture {
		st = C.tct_record_open(d.a, C.double(s.format.Rate), C.uint32_t(s.format.Rate*int(period/time.Millisecond)/1000), &lat)
	} else {
		st = C.tct_play_open(d.a, C.double(s.format.Rate), C.uint32_t(s.mask), &lat)
	}
	if err := status(st); err != nil {
		C.tct_audio_free(d.a)
		return nil, fmt.Errorf("cannot open a %d Hz, %d channel stream: %w", s.format.Rate, ch, err)
	}
	d.buf = make([]float32, d.frames*ch)
	if s.perm != nil {
		d.perm = make([]float32, d.frames*ch)
	}
	s.lock.Lock()
	s.latency = int(float64(lat) * float64(s.format.Rate))
	s.setQueued(0)
	s.lock.Unlock()
	return d, nil
}

func boolInt(b bool) C.int {
	if b {
		return 1
	}
	return 0
}

func (d *device) close() {
	C.tct_audio_close(d.a)
	C.tct_audio_free(d.a)
}

func (d *device) run() error {
	s := d.s
	t := time.NewTicker(period)
	defer t.Stop()
	check := time.Now().Add(reopenCheck)
	for {
		select {
		case <-s.quit:
			return nil
		case <-t.C:
		case <-s.kick:
		}
		s.lock.Lock()
		err := d.step()
		s.lock.Unlock()
		if err != nil {
			return err
		}
		if s.tick != nil {
			s.tick()
		}
		if now := time.Now(); now.After(check) {
			check = now.Add(reopenCheck)
			if C.tct_default_device(boolInt(s.capture)) != d.id {
				return nil
			}
			calls := C.tct_audio_calls(d.a)
			if d.started && now.Sub(d.startedAt) > reopenCheck && calls == d.calls {
				return errors.New("the device stopped")
			}
			d.calls = calls
		}
	}
}

// step brings the device in line with the stream's state and moves what
// sound there is. Called with the lock held.
func (d *device) step() error {
	s := d.s
	if s.flush {
		s.flush = false
		if s.capture {
			C.tct_record_flush(d.a)
		} else {
			C.tct_play_flush(d.a)
		}
		s.setQueued(0)
	}
	if !s.running {
		if d.started {
			d.started = false
			return status(C.tct_audio_stop(d.a))
		}
		return nil
	}
	if s.capture {
		if !d.started {
			C.tct_record_flush(d.a) // what came in before the last stop
			if err := d.start(); err != nil {
				return err
			}
		}
		d.record()
		return nil
	}
	d.play()
	if !d.started {
		return d.start()
	}
	return nil
}

func (d *device) start() error {
	d.started, d.startedAt, d.calls = true, time.Now(), C.tct_audio_calls(d.a)
	return status(C.tct_audio_start(d.a))
}

func (d *device) play() {
	s, ch := d.s, d.s.format.Channels
	fill := int(C.tct_play_fill(d.a))
	if free := d.frames - fill; free > 0 {
		if n := s.pull(d.buf[:free*ch]); n > 0 {
			src := d.buf[:n*ch]
			if s.perm != nil {
				permute(d.perm[:n*ch], src, s.perm)
				src = d.perm[:n*ch]
			}
			C.tct_play_write(d.a, (*C.float)(unsafe.Pointer(&src[0])), C.uint32_t(n))
			fill += n
		}
	}
	s.setQueued(fill)
}

func (d *device) record() {
	s, ch := d.s, d.s.format.Channels
	for {
		n := int(C.tct_record_read(d.a, (*C.float)(unsafe.Pointer(&d.buf[0])), C.uint32_t(d.frames)))
		if n == 0 {
			return
		}
		out := d.buf[:n*ch]
		if s.perm != nil {
			permute(d.perm[:n*ch], out, s.perm)
			out = d.perm[:n*ch]
		}
		s.push(out)
	}
}

// silentClock stands in for a missing device until it is time to look for
// one again.
func (s *stream) silentClock() {
	c := newSilentClock(s.format)
	t := time.NewTicker(silentPeriod)
	defer t.Stop()
	for end := time.Now().Add(reopenCheck); time.Now().Before(end); {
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
