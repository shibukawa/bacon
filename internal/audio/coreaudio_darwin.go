//go:build darwin && arm64

package audio

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ebitengine/purego"

	"github.com/shibukawa/bacon/internal/progdir"
)

// What runs on Core Audio's threads is C, in libbacon-audio.dylib, which
// bacon-contrib builds (macos/audio) and the installers put in lib/ beside
// bacon's bin/: Go must not run there. bacon loads it with purego. Without it,
// streams run on a silent clock, as on systems without host audio.

// audioABI is the BACON_AUDIO_ABI of the library this code is written for.
const audioABI = 1

// The library's functions (macos/audio/coreaudio.h of bacon-contrib).
var ca struct {
	abi        func() int32
	newAudio   func(ch, cap uint32) uintptr
	free       func(a uintptr)
	init       func()
	defaultDev func(input int32) uint32
	playOpen   func(a uintptr, rate float64, bitmap uint32, latency *float64) int32
	recordOpen func(a uintptr, rate float64, period uint32, uid uintptr, latency *float64) int32
	start      func(a uintptr) int32
	stop       func(a uintptr) int32
	close      func(a uintptr)
	playFill   func(a uintptr) uint32
	playWrite  func(a uintptr, src *float32, n uint32)
	playFlush  func(a uintptr)
	recordRead func(a uintptr, dst *float32, max uint32) uint32
	recFlush   func(a uintptr)
	calls      func(a uintptr) uint64
	tapOpen    func(t *tapDevice) int32
	tapClose   func(t *tapDevice)
	tapAccess  func() int32
	tapRequest func()
	micAccess  func() int32
	micRequest func()
}

// tapDevice is bacon_tap.
type tapDevice struct {
	tap, agg uint32
	uid      uintptr // CFStringRef
}

// Values of bacon_tap_access.
const (
	tapUnknown   = -1
	tapAllowed   = 0
	tapUndecided = 2
)

const audioObjectUnknown = 0

// libraryPaths lists where the library is looked for: $BACON_AUDIO_LIB, then
// lib/ beside bacon's bin/.
func libraryPaths() []string {
	var l []string
	if p := os.Getenv("BACON_AUDIO_LIB"); p != "" {
		l = append(l, p)
	}
	if dir := progdir.Dir(); dir != "" {
		l = append(l, filepath.Join(dir, "..", "lib", "libbacon-audio.dylib"))
	}
	return l
}

// loadLibrary loads the first library of libraryPaths that has this ABI.
var loadLibrary = sync.OnceValue(func() error {
	var errs []error
	for _, p := range libraryPaths() {
		err := loadFrom(p)
		if err == nil {
			ca.init()
			return nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", p, err))
	}
	if len(errs) == 0 {
		return errors.New("libbacon-audio.dylib not found (lib/ beside bacon's bin/, or BACON_AUDIO_LIB)")
	}
	return errors.Join(errs...)
})

func loadFrom(path string) error {
	if _, err := os.Stat(path); err != nil {
		return err
	}
	h, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return err
	}
	sym := func(fn any, name string) error {
		p, err := purego.Dlsym(h, "bacon_"+name)
		if err != nil {
			return fmt.Errorf("missing bacon_%s", name)
		}
		purego.RegisterFunc(fn, p)
		return nil
	}
	if err := sym(&ca.abi, "audio_abi"); err != nil {
		return err
	}
	if v := ca.abi(); v != audioABI {
		return fmt.Errorf("interface %d, bacon needs %d", v, audioABI)
	}
	for _, f := range []struct {
		fn   any
		name string
	}{
		{&ca.newAudio, "audio_new"}, {&ca.free, "audio_free"}, {&ca.init, "audio_init"},
		{&ca.defaultDev, "default_device"}, {&ca.playOpen, "play_open"}, {&ca.recordOpen, "record_open"},
		{&ca.start, "audio_start"}, {&ca.stop, "audio_stop"}, {&ca.close, "audio_close"},
		{&ca.playFill, "play_fill"}, {&ca.playWrite, "play_write"}, {&ca.playFlush, "play_flush"},
		{&ca.recordRead, "record_read"}, {&ca.recFlush, "record_flush"}, {&ca.calls, "audio_calls"},
		{&ca.tapOpen, "tap_open"}, {&ca.tapClose, "tap_close"}, {&ca.tapAccess, "tap_access"},
		{&ca.tapRequest, "tap_request"}, {&ca.micAccess, "mic_access"}, {&ca.micRequest, "mic_request"},
	} {
		if err := sym(f.fn, f.name); err != nil {
			return err
		}
	}
	return nil
}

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
	loopbackOnce sync.Once
	silentOnce   sync.Once
	missingOnce  sync.Once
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

func micAccess() int { return int(ca.micAccess()) }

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
	if err := loadLibrary(); err != nil {
		if h.Logf != nil {
			missingOnce.Do(func() { h.Logf("audio: no Core Audio, sound is discarded: %v", err) })
		}
		return openSilent(&s.silentStream)
	}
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

func status(st int32) error {
	if st != 0 {
		return osStatus(st)
	}
	return nil
}

type device struct {
	s         *stream
	a         uintptr    // bacon_audio
	tap       *tapDevice // with s.loopback
	id        uint32     // AudioObjectID
	frames    int        // what is handed over ahead of time
	buf, perm []float32
	started   bool
	startedAt time.Time
	calls     uint64
	heard     bool      // loopback: something but zeros came in
	quietFrom time.Time // loopback: since when only zeros did
}

func (s *stream) openDevice() (*device, error) {
	ch := s.format.Channels
	d := &device{s: s}
	var uid uintptr // CFStringRef
	if s.loopback {
		switch ca.tapAccess() {
		case tapAllowed, tapUnknown:
		case tapUndecided:
			askTapOnce.Do(func() { ca.tapRequest() })
			return nil, errors.New("waiting for the permission to record what the host plays")
		default:
			return nil, errors.New("macOS denies recording what the host plays (System Settings > Privacy & Security > Screen & System Audio Recording, the app that runs bacon)")
		}
		d.tap = &tapDevice{}
		if err := status(ca.tapOpen(d.tap)); err != nil {
			d.tap = nil
			return nil, fmt.Errorf("cannot tap what the host plays (macOS 14.2 or later is needed): %w", err)
		}
		d.id, uid = d.tap.agg, d.tap.uid
		if s.host.Logf != nil {
			loopbackOnce.Do(func() {
				s.host.Logf("audio: recording what the host plays; macOS asks once whether the app that runs bacon may (Screen & System Audio Recording)")
			})
		}
	} else if d.id = ca.defaultDev(boolInt(s.capture)); d.id == audioObjectUnknown {
		return nil, errors.New("no default device")
	}
	if s.capture && !s.loopback {
		switch micAccess() {
		case micAllowed:
		case micUndecided:
			askOnce.Do(func() { ca.micRequest() })
			return nil, errors.New("waiting for the permission to use the microphone")
		default:
			return nil, errors.New("macOS denies access to the microphone (System Settings > Privacy & Security > Microphone)")
		}
	}
	d.frames = s.format.Rate * int(bufferTime/time.Millisecond) / 1000
	// The ring holds more than is handed over, so that the callback may still
	// read what a flush dropped while new sound comes in.
	d.a = ca.newAudio(uint32(ch), uint32(4*d.frames))
	var lat float64
	var st int32
	if s.capture {
		st = ca.recordOpen(d.a, float64(s.format.Rate), uint32(s.format.Rate*int(period/time.Millisecond)/1000), uid, &lat)
	} else {
		st = ca.playOpen(d.a, float64(s.format.Rate), s.mask, &lat)
	}
	if err := status(st); err != nil {
		ca.free(d.a)
		d.closeTap()
		return nil, fmt.Errorf("cannot open a %d Hz, %d channel stream: %w", s.format.Rate, ch, err)
	}
	d.buf = make([]float32, d.frames*ch)
	if s.perm != nil {
		d.perm = make([]float32, d.frames*ch)
	}
	s.lock.Lock()
	s.latency = int(lat * float64(s.format.Rate))
	s.setQueued(0)
	s.lock.Unlock()
	return d, nil
}

func boolInt(b bool) int32 {
	if b {
		return 1
	}
	return 0
}

func (d *device) close() {
	ca.close(d.a)
	ca.free(d.a)
	d.closeTap()
}

func (d *device) closeTap() {
	if d.tap != nil {
		ca.tapClose(d.tap)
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
			if !s.loopback && ca.defaultDev(boolInt(s.capture)) != d.id {
				return nil
			}
			calls := ca.calls(d.a)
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
			ca.recFlush(d.a)
		} else {
			ca.playFlush(d.a)
		}
		s.setQueued(0)
	}
	if !s.running {
		if d.started {
			d.started = false
			return status(ca.stop(d.a))
		}
		return nil
	}
	if s.capture {
		if !d.started {
			ca.recFlush(d.a) // what came in before the last stop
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
	d.started, d.startedAt, d.calls = true, time.Now(), ca.calls(d.a)
	return status(ca.start(d.a))
}

func (d *device) play() {
	s, ch := d.s, d.s.format.Channels
	fill := int(ca.playFill(d.a))
	if free := d.frames - fill; free > 0 {
		if n := s.pull(d.buf[:free*ch]); n > 0 {
			src := d.buf[:n*ch]
			if s.perm != nil {
				permute(d.perm[:n*ch], src, s.perm)
				src = d.perm[:n*ch]
			}
			ca.playWrite(d.a, &src[0], uint32(n))
			fill += n
		}
	}
	s.setQueued(fill)
}

func (d *device) record() {
	s, ch := d.s, d.s.format.Channels
	for {
		n := int(ca.recordRead(d.a, &d.buf[0], uint32(d.frames)))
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
