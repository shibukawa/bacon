package audio

/*
#cgo LDFLAGS: -framework AudioToolbox -framework CoreAudio -framework CoreFoundation -framework AVFoundation -framework Foundation
// Why bacon wants the microphone and system audio, for macOS to show when
// bacon is the app it asks about.
#cgo LDFLAGS: -Wl,-sectcreate,__TEXT,__info_plist,${SRCDIR}/Info.plist
#include <stdlib.h>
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
// Recording what the host plays (Loopback) records a process tap of every
// process (macOS 14.2 and later; silence before). macOS asks the user once
// whether the app responsible for bacon may record system audio; denied, the
// tap is silent.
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
	silentOnce   sync.Once
	askOnce      sync.Once
	askTapOnce   sync.Once
)

// silentReport is how long a loopback stream records nothing but zeros
// before it says that it may not be allowed to.
const silentReport = 5 * time.Second

// Values of micAccess.
const (
	micUndecided = 0
	micAllowed   = 3
)

func micAccess() int { return int(C.bacon_mic_access()) }

type stream struct {
	silentStream
	host     *Host
	capture  bool
	loopback bool // capture what the host plays

	mask uint32
	perm []int // nil if the channel order needs no change

	// Guarded by lock.
	latency   int
	lastError string
}

func (h *Host) Play(p Player) Stream {
	return h.open(&stream{host: h, silentStream: silentStream{format: p.Format, lock: p.Lock, pull: p.Pull, tick: p.Tick}})
}

func (h *Host) Record(r Recorder) Stream {
	return h.open(&stream{host: h, silentStream: silentStream{format: r.Format, lock: r.Lock, push: r.Push, tick: r.Tick}, capture: true, loopback: r.Loopback})
}

func (h *Host) open(s *stream) Stream {
	initOnce.Do(func() { C.bacon_audio_init() })
	s.mask, s.perm = s.format.order()
	if identity(s.perm) {
		s.perm = nil
	} else if s.capture {
		s.perm = inverse(s.perm)
	}
	s.init()
	go s.run()
	return s
}

func (s *stream) Latency() int { return s.latency }

// run uses the default device until that fails or changes, and the silent
// clock while there is none.
func (s *stream) run() {
	defer close(s.done)
	for !s.quitting() {
		d, err := s.openDevice()
		if err != nil {
			s.report(err)
			s.silence(time.Now().Add(reopenCheck)) // then look for a device again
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
		switch {
		case s.loopback:
			kind = "loopback"
		case s.capture:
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
	a         *C.bacon_audio
	tap       *C.bacon_tap // with s.loopback
	id        C.AudioObjectID
	frames    int // what is handed over ahead of time
	buf, perm []float32
	started   bool
	startedAt time.Time
	calls     C.uint64_t
	heard     bool      // loopback: something but zeros came in
	quietFrom time.Time // loopback: since when only zeros did
}

func (s *stream) openDevice() (*device, error) {
	ch := s.format.Channels
	d := &device{s: s}
	var uid C.CFStringRef
	if s.loopback {
		switch C.bacon_tap_access() {
		case C.BACON_TAP_ALLOWED, C.BACON_TAP_UNKNOWN:
		case C.BACON_TAP_UNDECIDED:
			askTapOnce.Do(func() { C.bacon_tap_request() })
			return nil, errors.New("waiting for the permission to record what the host plays")
		default:
			return nil, errors.New("macOS denies recording what the host plays (System Settings > Privacy & Security > Screen & System Audio Recording, the app that runs bacon)")
		}
		d.tap = (*C.bacon_tap)(C.calloc(1, C.sizeof_bacon_tap))
		if err := status(C.bacon_tap_open(d.tap)); err != nil {
			C.free(unsafe.Pointer(d.tap))
			return nil, fmt.Errorf("cannot tap what the host plays (macOS 14.2 or later is needed): %w", err)
		}
		d.id, uid = d.tap.agg, d.tap.uid
		if s.host.Logf != nil {
			loopbackOnce.Do(func() {
				s.host.Logf("audio: recording what the host plays; macOS asks once whether the app that runs bacon may (Screen & System Audio Recording)")
			})
		}
	} else if d.id = C.bacon_default_device(boolInt(s.capture)); d.id == C.kAudioObjectUnknown {
		return nil, errors.New("no default device")
	}
	if s.capture && !s.loopback {
		switch micAccess() {
		case micAllowed:
		case micUndecided:
			askOnce.Do(func() { C.bacon_mic_request() })
			return nil, errors.New("waiting for the permission to use the microphone")
		default:
			return nil, errors.New("macOS denies access to the microphone (System Settings > Privacy & Security > Microphone)")
		}
	}
	d.frames = s.format.Rate * int(bufferTime/time.Millisecond) / 1000
	// The ring holds more than is handed over, so that the callback may still
	// read what a flush dropped while new sound comes in.
	d.a = C.bacon_audio_new(C.uint32_t(ch), C.uint32_t(4*d.frames))
	var lat C.double
	var st C.OSStatus
	if s.capture {
		st = C.bacon_record_open(d.a, C.double(s.format.Rate), C.uint32_t(s.format.Rate*int(period/time.Millisecond)/1000), uid, &lat)
	} else {
		st = C.bacon_play_open(d.a, C.double(s.format.Rate), C.uint32_t(s.mask), &lat)
	}
	if err := status(st); err != nil {
		C.bacon_audio_free(d.a)
		d.closeTap()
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
	C.bacon_audio_close(d.a)
	C.bacon_audio_free(d.a)
	d.closeTap()
}

func (d *device) closeTap() {
	if d.tap != nil {
		C.bacon_tap_close(d.tap)
		C.free(unsafe.Pointer(d.tap))
		d.tap = nil
	}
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
			// The tap follows what plays, wherever it plays.
			if !s.loopback && C.bacon_default_device(boolInt(s.capture)) != d.id {
				return nil
			}
			calls := C.bacon_audio_calls(d.a)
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
			C.bacon_record_flush(d.a)
		} else {
			C.bacon_play_flush(d.a)
		}
		s.setQueued(0)
	}
	if !s.running {
		if d.started {
			d.started = false
			return status(C.bacon_audio_stop(d.a))
		}
		return nil
	}
	if s.capture {
		if !d.started {
			C.bacon_record_flush(d.a) // what came in before the last stop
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
	d.started, d.startedAt, d.calls = true, time.Now(), C.bacon_audio_calls(d.a)
	return status(C.bacon_audio_start(d.a))
}

func (d *device) play() {
	s, ch := d.s, d.s.format.Channels
	fill := int(C.bacon_play_fill(d.a))
	if free := d.frames - fill; free > 0 {
		if n := s.pull(d.buf[:free*ch]); n > 0 {
			src := d.buf[:n*ch]
			if s.perm != nil {
				permute(d.perm[:n*ch], src, s.perm)
				src = d.perm[:n*ch]
			}
			C.bacon_play_write(d.a, (*C.float)(unsafe.Pointer(&src[0])), C.uint32_t(n))
			fill += n
		}
	}
	s.setQueued(fill)
}

func (d *device) record() {
	s, ch := d.s, d.s.format.Channels
	for {
		n := int(C.bacon_record_read(d.a, (*C.float)(unsafe.Pointer(&d.buf[0])), C.uint32_t(d.frames)))
		if n == 0 {
			return
		}
		out := d.buf[:n*ch]
		if s.loopback {
			d.listen(out)
		}
		if s.perm != nil {
			permute(d.perm[:n*ch], out, s.perm)
			out = d.perm[:n*ch]
		}
		s.push(out)
	}
}

// listen notices a loopback stream that has only ever recorded zeros for a
// while, which is what a tap gives when macOS does not allow it, and says so
// once.
func (d *device) listen(src []float32) {
	if d.heard {
		return
	}
	for _, v := range src {
		if v != 0 {
			d.heard = true
			return
		}
	}
	now := time.Now()
	if d.quietFrom.IsZero() {
		d.quietFrom = now
	} else if now.Sub(d.quietFrom) > silentReport && d.s.host.Logf != nil {
		silentOnce.Do(func() {
			d.s.host.Logf("audio loopback: only silence so far; if the host plays something, allow the app that runs bacon (the terminal, or bacon) in System Settings > Privacy & Security > Screen & System Audio Recording")
		})
	}
}
