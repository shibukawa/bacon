package audio

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Host is the sound server of the Linux desktop: PulseAudio, or PipeWire,
// which speaks the same protocol. (Package pulse is the other end of it, for
// containers.) Every stream has a connection of its own; the server resamples,
// mixes and moves streams to other devices. While there is no server a stream
// runs on a silent clock.
type Host struct {
	// Logf reports why a device cannot be used. Optional.
	Logf func(format string, args ...any)
}

// SystemName names the host's audio devices ("Linux output"); ShortName
// and LongName name its audio system in /proc/asound/cards.
const (
	SystemName = "Linux"
	ShortName  = "Linux audio"
	LongName   = "Linux audio (PulseAudio)"
)

const (
	// pulseBuffer is how much sound is handed to the server ahead of time.
	pulseBuffer = 40 * time.Millisecond
	// pulseRetry is how long a stream waits before it looks for a server again.
	pulseRetry   = time.Second
	pulseTimeout = 5 * time.Second
	pulseCookie  = 256 // bytes

	pulseVersion    = 32
	pulseMinVersion = 22 // of PulseAudio 1.0
	pulseInvalid    = 0xffffffff
	pulseMaxPacket  = 16 << 20
	pulseFloat32LE  = 5
)

const (
	pulseError           = 0
	pulseReply           = 2
	pulseCreatePlayback  = 3
	pulseCreateRecord    = 5
	pulseAuth            = 8
	pulseSetClientName   = 9
	pulseDrainPlayback   = 12
	pulsePlaybackLatency = 14
	pulseCorkPlayback    = 41
	pulseFlushPlayback   = 42
	pulseRecordLatency   = 57
	pulseCorkRecord      = 58
	pulseFlushRecord     = 59
	pulseRequest         = 61
	pulsePlaybackKilled  = 64
	pulseRecordKilled    = 65
)

// PulseSockets are the sockets where the sound server may listen, the
// preferred one first.
func PulseSockets() []string {
	if env := os.Getenv("PULSE_SERVER"); env != "" {
		var out []string
		for _, s := range strings.Fields(env) {
			if strings.HasPrefix(s, "{") { // {machine-id}address
				_, s, _ = strings.Cut(s, "}")
			}
			if s = strings.TrimPrefix(s, "unix:"); strings.HasPrefix(s, "/") {
				out = append(out, s)
			}
		}
		return out
	}
	var out []string
	if d := os.Getenv("PULSE_RUNTIME_PATH"); d != "" {
		out = append(out, filepath.Join(d, "native"))
	}
	run := cmp.Or(os.Getenv("XDG_RUNTIME_DIR"), fmt.Sprintf("/run/user/%d", os.Getuid()))
	return append(out, filepath.Join(run, "pulse/native"), "/run/pulse/native", "/mnt/wslg/PulseServer")
}

// PulseCookies are the files that may have the secret which the server asks
// users other than its own for.
func PulseCookies() []string {
	var out []string
	if f := os.Getenv("PULSE_COOKIE"); f != "" {
		out = append(out, f)
	}
	if d, err := os.UserConfigDir(); err == nil {
		out = append(out, filepath.Join(d, "pulse/cookie"))
	}
	if d, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(d, ".pulse-cookie"))
	}
	return out
}

type pulseStream struct {
	silentStream
	host     *Host
	loopback bool

	// Guarded by lock.
	latency   int
	lastError string
}

func (h *Host) Play(p Player) Stream {
	return (&pulseStream{host: h, silentStream: silentStream{format: p.Format, lock: p.Lock, pull: p.Pull, tick: p.Tick}}).open()
}

func (h *Host) Record(r Recorder) Stream {
	return (&pulseStream{host: h, loopback: r.Loopback,
		silentStream: silentStream{format: r.Format, lock: r.Lock, push: r.Push, tick: r.Tick}}).open()
}

func (s *pulseStream) open() Stream {
	s.init()
	go func() {
		defer close(s.done)
		for !s.quitting() {
			c, err := s.connect()
			if err == nil {
				err = c.run()
				c.nc.Close()
				s.lock.Lock()
				s.setQueued(0)
				s.latency = 0
				s.lock.Unlock()
			}
			if err != nil {
				s.report(err)
				s.silence(time.Now().Add(pulseRetry))
			}
		}
	}()
	return s
}

func (s *pulseStream) Latency() int { return s.latency }

// report logs an error once until a different one occurs.
func (s *pulseStream) report(err error) {
	if msg := err.Error(); msg != s.lastError && s.host.Logf != nil {
		s.lastError = msg
		kind := "output"
		if s.push != nil {
			kind = "input"
		}
		s.host.Logf("audio %s: %s", kind, msg)
	}
}

// pulseConn is the connection of a stream to the server.
type pulseConn struct {
	s       *pulseStream
	nc      net.Conn
	tag     uint32
	channel uint32 // of the stream

	dead chan struct{} // closed when receive has ended
	err  error         // why; read after dead

	// Guarded by s.lock.
	credit    int    // bytes that the server asked for
	sent      int    // frames sent so far
	asked     uint32 // tag of the request for the latency that has no answer yet
	sentAsked int    // sent at that time
	drain     uint32 // tag of the drain that has no answer yet
	sentDrain int    // sent at that time
}

func (s *pulseStream) connect() (_ *pulseConn, err error) {
	err = errors.New("no sound server (PulseAudio or PipeWire) found")
	var nc net.Conn
	for _, path := range PulseSockets() {
		var e error
		if nc, e = net.DialTimeout("unix", path, pulseTimeout); e == nil {
			break
		} else if !errors.Is(e, os.ErrNotExist) {
			err = e
		}
	}
	if nc == nil {
		return nil, err
	}
	c := &pulseConn{s: s, nc: nc, dead: make(chan struct{})}
	nc.SetDeadline(time.Now().Add(pulseTimeout))
	if err := c.open(); err != nil {
		nc.Close()
		return nil, err
	}
	nc.SetDeadline(time.Time{})
	go func() {
		defer close(c.dead)
		c.err = c.receive()
	}()
	return c, nil
}

// open introduces bacon to the server and makes the stream, which starts
// paused.
func (c *pulseConn) open() error {
	s := c.s
	cookie := make([]byte, pulseCookie)
	for _, f := range PulseCookies() {
		if b, err := os.ReadFile(f); err == nil && len(b) == pulseCookie {
			cookie = b
			break
		}
	}
	r, err := c.call(pulseAuth, new(pulseWriter).u32(pulseVersion).arbitrary(cookie))
	if err != nil {
		return err
	}
	if v := r.u32() & 0xffff; r.err != nil || v < pulseMinVersion {
		return fmt.Errorf("the sound server is too old (protocol %d)", v)
	}
	if _, err := c.call(pulseSetClientName, new(pulseWriter).props("application.name", "bacon")); err != nil {
		return err
	}

	f := s.format
	frame := uint32(4 * f.Channels)
	bytes := func(d time.Duration) uint32 { return uint32(int64(d)*int64(f.Rate)/int64(time.Second)) * frame }
	w := new(pulseWriter)
	w.b = append(w.b, 'a', pulseFloat32LE, byte(f.Channels))
	w.raw32(uint32(f.Rate))
	w.b = append(append(w.b, 'm', byte(f.Channels)), pulseMap(f)...)
	w.u32(pulseInvalid) // the device: by name
	volumes := func() {
		w.b = append(w.b, 'v', byte(f.Channels))
		for range f.Channels {
			w.raw32(0x10000)
		}
	}
	if s.push == nil {
		w.str("") // the default one
		w.u32(pulseInvalid).bools(true)
		// Playing starts with the first frame, again after the stream ran dry.
		w.u32(bytes(pulseBuffer)).u32(frame).u32(bytes(silentPeriod)).u32(0)
		volumes()
		w.bools(false, false, false, false, false, false, false)
		w.bools(false, true) // not muted; adjust the latency of the device
		w.props("media.name", "bacon")
		w.bools(false, false, false, false, false, false, false)
		w.u8(0) // formats: the one above
		r, err = c.call(pulseCreatePlayback, w)
	} else {
		if s.loopback {
			w.str("@DEFAULT_MONITOR@")
		} else {
			w.str("")
		}
		w.u32(pulseInvalid).bools(true).u32(bytes(silentPeriod))
		w.bools(false, false, false, false, false, false, false)
		w.bools(false, true) // no peaks; adjust the latency
		w.props("media.name", "bacon")
		w.u32(pulseInvalid).bools(false, false, false)
		w.u8(0)
		volumes()
		w.bools(false, false, false, false, false)
		r, err = c.call(pulseCreateRecord, w)
	}
	if err != nil {
		return err
	}
	c.channel = r.u32()
	r.u32()
	if s.push == nil {
		c.credit = int(r.u32())
	}
	return r.err
}

// pulseMap is the channel map (pa_channel_position_t) of a format.
func pulseMap(f Format) []byte {
	m := make([]byte, f.Channels)
	if f.Channels == 1 {
		return m // mono
	}
	if mask, _ := f.order(); mask != 0 {
		known := map[uint32]byte{FrontLeft: 1, FrontRight: 2, FrontCenter: 3, BackCenter: 4, BackLeft: 5, BackRight: 6,
			LFE: 7, FrontLeftOf: 8, FrontRightOf: 9, SideLeft: 10, SideRight: 11}
		for i, p := range f.Layout {
			m[i] = known[p]
		}
		return m
	}
	if f.Channels == 4 {
		copy(m, []byte{1, 2, 5, 6})
	} else {
		copy(m, []byte{1, 2, 3, 7, 5, 6, 10, 11})
	}
	return m
}

// run keeps the stream of the server in line with s until s is closed (nil)
// or the server fails.
func (c *pulseConn) run() error {
	s := c.s
	cork, flush, latency := uint32(pulseCorkPlayback), uint32(pulseFlushPlayback), uint32(pulsePlaybackLatency)
	if s.push != nil {
		cork, flush, latency = pulseCorkRecord, pulseFlushRecord, pulseRecordLatency
	}
	ch := s.format.Channels
	buf := make([]float32, max(s.format.Rate/10, 1)*ch)
	started := false
	t := time.NewTicker(silentPeriod)
	defer t.Stop()
	for {
		var n int
		s.lock.Lock()
		flushed, running := s.flush, s.running
		if flushed {
			s.flush, c.asked, c.drain = false, 0, 0 // the answers would be of before
			s.setQueued(0)
		}
		drain := uint32(0)
		if running && s.pull != nil {
			if want := min(c.credit/4, len(buf)) / ch * ch; want > 0 {
				n = s.pull(buf[:want])
				c.credit -= n * ch * 4
				c.sent += n
				s.setQueued(s.Queued() + n)
				// The owner has nothing more for now. The server may keep
				// back what it has, less than one of its periods or than
				// the prebuffer, until more comes (PipeWire does): ask it
				// to play that out, or Queued would never reach 0.
				if n == 0 && c.drain == 0 && s.Queued() > 0 {
					c.tag++
					drain, c.drain, c.sentDrain = c.tag, c.tag, c.sent
				}
			}
		}
		ask := uint32(0)
		if running && c.asked == 0 {
			c.tag++
			ask, c.asked, c.sentAsked = c.tag, c.tag, c.sent
		}
		s.lock.Unlock()

		if flushed {
			if err := c.send(flush, new(pulseWriter).u32(c.channel)); err != nil {
				return err
			}
		}
		if running != started {
			started = running
			if err := c.send(cork, new(pulseWriter).u32(c.channel).bools(!running)); err != nil {
				return err
			}
		}
		if n > 0 {
			b := make([]byte, 0, n*ch*4)
			for _, v := range buf[:n*ch] {
				b = binary.LittleEndian.AppendUint32(b, math.Float32bits(v))
			}
			if err := c.packet(c.channel, b); err != nil {
				return err
			}
		}
		if drain != 0 {
			w := new(pulseWriter).u32(pulseDrainPlayback).u32(drain).u32(c.channel)
			if err := c.packet(pulseInvalid, w.b); err != nil {
				return err
			}
		}
		if ask != 0 {
			now := time.Now()
			w := new(pulseWriter).u32(latency).u32(ask).u32(c.channel)
			w.b = append(w.b, 'T')
			w.raw32(uint32(now.Unix()))
			w.raw32(uint32(now.Nanosecond() / 1000))
			if err := c.packet(pulseInvalid, w.b); err != nil {
				return err
			}
		}
		if s.tick != nil {
			s.tick()
		}
		tick := t.C
		if !running {
			tick = nil
		}
		select {
		case <-s.quit:
			return nil
		case <-c.dead:
			return c.err
		case <-s.kick:
		case <-tick:
		}
	}
}

// receive handles what the server sends.
func (c *pulseConn) receive() error {
	s := c.s
	var samples []float32
	for {
		channel, b, err := c.read()
		if err != nil {
			return fmt.Errorf("the sound server is gone: %w", err)
		}
		if channel != pulseInvalid {
			if s.push == nil || channel != c.channel {
				continue
			}
			samples = samples[:0]
			for ; len(b) >= 4; b = b[4:] {
				samples = append(samples, math.Float32frombits(binary.LittleEndian.Uint32(b)))
			}
			samples = samples[:len(samples)/s.format.Channels*s.format.Channels]
			s.lock.Lock()
			if s.running && len(samples) > 0 {
				s.push(samples)
			}
			s.lock.Unlock()
			if s.tick != nil {
				s.tick()
			}
			continue
		}
		r := &pulseReader{b: b}
		switch cmd, tag := r.u32(), r.u32(); cmd {
		case pulseRequest:
			ch, n := r.u32(), r.u32()
			if r.err == nil && ch == c.channel && n < pulseMaxPacket {
				s.lock.Lock()
				c.credit = min(c.credit+int(n), pulseMaxPacket)
				s.lock.Unlock()
				s.wake()
			}
		case pulseReply, pulseError:
			s.lock.Lock()
			if tag == c.asked {
				c.asked = 0
				if cmd == pulseReply {
					c.measured(r)
				}
			}
			drained := tag == c.drain
			if drained {
				c.drain = 0
				if cmd == pulseReply && c.sent == c.sentDrain {
					s.setQueued(0) // everything has been played
				}
			}
			s.lock.Unlock()
			if drained {
				s.wake()
			}
		case pulsePlaybackKilled, pulseRecordKilled:
			return errors.New("the sound server ended the stream")
		}
	}
}

// measured takes the answer to a request for the latency. Called with s.lock
// held.
func (c *pulseConn) measured(r *pulseReader) {
	s := c.s
	sink, source := r.tag64('U'), r.tag64('U')
	r.take(1 + 2*9) // whether it plays; the time here and there
	written, read := int64(r.tag64('r')), int64(r.tag64('r'))
	if r.err != nil {
		return
	}
	usec := sink
	if s.push != nil {
		usec = source
	}
	s.latency = int(min(usec, 10e6) * uint64(s.format.Rate) / 1e6)
	if s.push == nil {
		s.setQueued(max(int((written-read)/int64(4*s.format.Channels))+c.sent-c.sentAsked, 0))
	}
}

// ---- messages ----

// packet sends a packet: a message (channel pulseInvalid) or sound.
func (c *pulseConn) packet(channel uint32, b []byte) error {
	h := make([]byte, 20, 20+len(b)) // length, channel, offset (64 bits), flags
	binary.BigEndian.PutUint32(h, uint32(len(b)))
	binary.BigEndian.PutUint32(h[4:], channel)
	c.nc.SetWriteDeadline(time.Now().Add(pulseTimeout))
	_, err := c.nc.Write(append(h, b...))
	return err
}

func (c *pulseConn) read() (channel uint32, b []byte, err error) {
	var h [20]byte
	if _, err := io.ReadFull(c.nc, h[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(h[:])
	if n > pulseMaxPacket {
		return 0, nil, errPulseMessage
	}
	b = make([]byte, n)
	_, err = io.ReadFull(c.nc, b)
	return binary.BigEndian.Uint32(h[4:]), b, err
}

// send sends a command. Nobody waits for the answer.
func (c *pulseConn) send(cmd uint32, w *pulseWriter) error {
	c.s.lock.Lock()
	c.tag++
	tag := c.tag
	c.s.lock.Unlock()
	return c.packet(pulseInvalid, append(new(pulseWriter).u32(cmd).u32(tag).b, w.b...))
}

// call sends a command and returns the answer. Only before receive runs.
func (c *pulseConn) call(cmd uint32, w *pulseWriter) (*pulseReader, error) {
	if err := c.send(cmd, w); err != nil {
		return nil, err
	}
	for {
		ch, b, err := c.read()
		if err != nil {
			return nil, err
		}
		if ch != pulseInvalid {
			continue
		}
		r := &pulseReader{b: b}
		switch kind, tag := r.u32(), r.u32(); {
		case r.err != nil:
			return nil, r.err
		case tag != c.tag:
		case kind == pulseReply:
			return r, nil
		case kind == pulseError:
			code := r.u32()
			switch code {
			case 1:
				return nil, errors.New("the sound server denies access")
			case 5:
				return nil, errors.New("the sound server has no such device")
			}
			return nil, fmt.Errorf("the sound server refuses the stream (error %d)", code)
		}
	}
}

// pulseWriter makes the tagged values of a message.
type pulseWriter struct{ b []byte }

func (w *pulseWriter) raw32(v uint32) { w.b = binary.BigEndian.AppendUint32(w.b, v) }
func (w *pulseWriter) u32(v uint32) *pulseWriter {
	w.b = append(w.b, 'L')
	w.raw32(v)
	return w
}
func (w *pulseWriter) u8(v uint8) { w.b = append(w.b, 'B', v) }

// str writes a string; an empty one is none at all.
func (w *pulseWriter) str(s string) {
	if s == "" {
		w.b = append(w.b, 'N')
		return
	}
	w.b = append(append(append(w.b, 't'), s...), 0)
}

func (w *pulseWriter) bools(vs ...bool) *pulseWriter {
	for _, v := range vs {
		if v {
			w.b = append(w.b, '1')
		} else {
			w.b = append(w.b, '0')
		}
	}
	return w
}

func (w *pulseWriter) arbitrary(b []byte) *pulseWriter {
	w.b = append(w.b, 'x')
	w.raw32(uint32(len(b)))
	w.b = append(w.b, b...)
	return w
}

// props writes a property list with one entry.
func (w *pulseWriter) props(key, value string) *pulseWriter {
	w.b = append(w.b, 'P')
	w.str(key)
	w.u32(uint32(len(value) + 1)).arbitrary(append([]byte(value), 0))
	w.b = append(w.b, 'N')
	return w
}

var errPulseMessage = errors.New("malformed message")

// pulseReader reads them. After an error it returns zero values.
type pulseReader struct {
	b   []byte
	err error
}

func (r *pulseReader) take(n int) []byte {
	if r.err != nil || n > len(r.b) {
		r.err = errPulseMessage
		return make([]byte, n)
	}
	b := r.b[:n]
	r.b = r.b[n:]
	return b
}

func (r *pulseReader) u32() uint32 {
	b := r.take(5)
	if b[0] != 'L' {
		r.err = errPulseMessage
		return 0
	}
	return binary.BigEndian.Uint32(b[1:])
}

func (r *pulseReader) tag64(tag byte) uint64 {
	b := r.take(9)
	if b[0] != tag {
		r.err = errPulseMessage
		return 0
	}
	return binary.BigEndian.Uint64(b[1:])
}
