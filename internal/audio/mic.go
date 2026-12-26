package audio

import (
	"context"
	"errors"
	"sync"
	"time"

	hwaudio "github.com/shibukawa/hwcamera/audio"
)

// Mic records from the host's microphone with hwcamera's audio package (Core
// Audio's AudioQueue on macOS, PulseAudio on Linux, WASAPI on Windows), which
// needs no library of bacon's own. Playback, and recording what the host
// plays (Loopback), stay with Backend.
type Mic struct {
	Backend Backend
	// Host opens the microphone; nil is HostMic, this process's.
	Host MicHost
	// Logf reports why the microphone cannot be used. Optional.
	Logf func(format string, args ...any)
}

// MicHost is where the microphone is: this process (HostMic), or another
// that may open it when this one may not (bacon serve, for a container's
// process on Windows).
type MicHost interface {
	// Microphones are the host's audio inputs.
	Microphones(ctx context.Context) []string
	// Open opens the default one for samples at rate, of channels
	// interleaved.
	Open(ctx context.Context, rate, channels int) (MicSource, error)
}

// MicSource is an open microphone.
type MicSource interface {
	// Read returns the next samples; they are the caller's until the next.
	Read(ctx context.Context) ([]float32, error)
	Close() error
}

// HostMic is the microphone of this process, through hwcamera.
type HostMic struct{}

func (HostMic) Microphones(ctx context.Context) []string { return Microphones(ctx) }

func (HostMic) Open(ctx context.Context, rate, channels int) (MicSource, error) {
	dev, err := hwaudio.Open(ctx, "", hwaudio.WithSampleRate(rate),
		hwaudio.WithChannels(channels), hwaudio.WithFormat(hwaudio.F32), hwaudio.WithPeriod(micPeriod))
	if err != nil {
		return nil, err
	}
	return hostMicSource{dev}, nil
}

type hostMicSource struct{ m *hwaudio.Mic }

func (s hostMicSource) Read(ctx context.Context) ([]float32, error) {
	b, err := s.m.Read(ctx)
	if err != nil {
		return nil, err
	}
	return b.F32(), nil
}

func (s hostMicSource) Close() error { return s.m.Close() }

// ErrMicPermission is the error of a microphone that the host does not
// allow.
var ErrMicPermission = hwaudio.ErrPermission

func (m *Mic) Play(p Player) Stream { return m.Backend.Play(p) }

func (m *Mic) Record(r Recorder) Stream {
	if r.Loopback {
		return m.Backend.Record(r)
	}
	s := &micStream{mic: m, silentStream: silentStream{format: r.Format, lock: r.Lock, push: r.Push, tick: r.Tick}}
	s.init()
	go s.run()
	return s
}

// Microphones are the host's audio inputs (not the monitors of its outputs).
func Microphones(ctx context.Context) []string {
	devs, err := hwaudio.Devices(ctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, d := range devs {
		if !d.Monitor {
			out = append(out, d.Name)
		}
	}
	return out
}

const (
	micPeriod = 10 * time.Millisecond
	micRetry  = time.Second // after the microphone failed to open
)

// micStream holds the microphone open while it runs, and closes it when it
// is stopped (macOS shows that it is in use). Without one it records
// silence, in real time, and tries again.
type micStream struct {
	silentStream
	mic     *Mic
	lastErr string
}

func (s *micStream) run() {
	defer close(s.done)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-s.quit
		cancel()
	}()
	for !s.quitting() {
		if !s.isRunning() {
			select {
			case <-s.quit:
				return
			case <-s.kick:
			}
			continue
		}
		host := s.mic.Host
		if host == nil {
			host = HostMic{}
		}
		dev, err := host.Open(ctx, s.format.Rate, s.format.Channels)
		if err != nil {
			s.report(err)
			s.silence(time.Now().Add(micRetry))
			continue
		}
		s.record(ctx, dev)
		dev.Close()
	}
}

func (s *micStream) isRunning() bool {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.running
}

// record hands what the microphone gives to the owner until the stream
// stops or the microphone fails.
func (s *micStream) record(ctx context.Context, dev MicSource) {
	for {
		b, err := dev.Read(ctx)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				s.report(err)
			}
			return
		}
		s.lock.Lock()
		running := s.running
		s.flush = false
		if running {
			s.push(b)
		}
		s.setQueued(0)
		s.lock.Unlock()
		if s.tick != nil {
			s.tick()
		}
		if !running {
			return // closes the microphone
		}
	}
}

var micReported sync.Map // the errors reported, once each

func (s *micStream) report(err error) {
	msg := err.Error()
	if msg == s.lastErr || s.mic.Logf == nil {
		return
	}
	s.lastErr = msg
	if _, seen := micReported.LoadOrStore(msg, true); seen {
		return
	}
	if errors.Is(err, hwaudio.ErrPermission) {
		s.mic.Logf("audio: the microphone is not allowed; recording is silent (System Settings > Privacy & Security > Microphone, for the app that runs bacon): %v", err)
		return
	}
	s.mic.Logf("audio: no microphone, recording is silent: %v", err)
}
