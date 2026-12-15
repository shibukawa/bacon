package pulse

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/shibukawa/bacon/internal/audio"
)

// Backend is what the server plays and records through.
type Backend = audio.Backend

const (
	maxQueue = 4 << 20
	unset    = 0xFFFFFFFF
	// deviceTime is roughly what the backend takes ahead of time.
	deviceTime = 40 * time.Millisecond
)

// Seek modes of a data packet.
const (
	seekRelative       = 0
	seekAbsolute       = 1
	seekRelativeOnRead = 2
	seekRelativeEnd    = 3
)

type bufferAttr struct{ maxlength, tlength, prebuf, minreq, fragsize uint32 }

// stream is what playback and recording have in common.
type stream struct {
	c       *conn
	index   uint32 // the client's channel
	device  uint32 // index of the sink input or source output
	spec    sampleSpec
	cmap    []byte
	attr    bufferAttr
	monitor bool // recording what is played

	mu     sync.Mutex
	corked bool
	level  *level
	props  proplist
	out    audio.Stream
	tmp    []float32
}

func (s *stream) format() audio.Format {
	return audio.Format{Rate: int(s.spec.rate), Channels: int(s.spec.channels), Layout: layout(s.cmap)}
}

// apply scales interleaved samples by the stream's and the device's volume.
func (s *stream) apply(x []float32, device *level) {
	ch := int(s.spec.channels)
	for c := 0; c < ch; c++ {
		g := s.level.gain(c, ch) * device.gain(c, ch)
		if g == 1 {
			continue
		}
		for i := c; i < len(x); i += ch {
			x[i] *= g
		}
	}
}

func (s *stream) formatInfo() formatInfo {
	names := make([]string, len(s.cmap))
	for i, p := range s.cmap {
		names[i] = positionName(p)
	}
	quote := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	return formatInfo{encodingPCM, proplist{
		"format.sample_format": quote(formatNames[s.spec.format]),
		"format.rate":          quote(s.spec.rate),
		"format.channels":      quote(s.spec.channels),
		"format.channel_map":   quote(strings.Join(names, ",")),
	}}
}

// playback is a stream a client plays.
type playback struct {
	stream
	q            []byte // q[0] is at readIndex
	read, wrote  int64  // stream positions in bytes
	missing      int64  // consumed but not asked for again
	prebuffering bool
	idle         bool // ran dry, client told
	drains       []uint32
	playingFor   uint64
	underrunFor  uint64
}

func (p *playback) fixAttr(a bufferAttr, adjust bool) {
	frame := uint32(p.spec.frame())
	round := func(v uint32) uint32 { return v / frame * frame }
	dev := uint32(p.spec.bytes(deviceTime))
	if a.maxlength == unset || a.maxlength > maxQueue {
		a.maxlength = maxQueue
	}
	a.maxlength = max(round(a.maxlength), frame)
	if a.tlength == unset {
		a.tlength = uint32(min(p.spec.bytes(2*time.Second), maxQueue))
	}
	a.tlength = min(a.tlength, a.maxlength)
	if a.minreq == unset {
		a.minreq = min(uint32(p.spec.bytes(20*time.Millisecond)), a.tlength/4)
	}
	a.minreq = max(round(a.minreq), frame)
	if adjust {
		// The client names the total latency, the device's share included.
		a.tlength -= min(a.tlength, dev)
		a.minreq = min(a.minreq, max(round(dev/2), frame))
		a.tlength = max(a.tlength, 2*a.minreq)
	} else {
		a.tlength = max(a.tlength, dev+2*a.minreq)
	}
	a.tlength = round(a.tlength)
	a.maxlength = max(a.maxlength, a.tlength)
	a.minreq = min(a.minreq, a.tlength)
	if limit := a.tlength + frame - a.minreq; a.prebuf == unset || a.prebuf > limit {
		a.prebuf = limit
	}
	a.prebuf = round(a.prebuf)
	p.missing += int64(a.tlength) - int64(p.attr.tlength)
	p.attr = a
}

// request returns how many bytes to ask the client for.
func (p *playback) request() uint32 {
	if p.missing <= 0 || (p.missing < int64(p.attr.minreq) && !p.prebuffering) {
		return 0
	}
	n := p.missing
	p.missing = 0
	return uint32(n)
}

func (p *playback) sendRequest() {
	p.mu.Lock()
	n := p.request()
	p.mu.Unlock()
	if n > 0 {
		p.c.send(message(cmdRequest, invalidIndex).u32(p.index).u32(n))
	}
}

// write queues a data packet.
func (p *playback) write(b []byte, offset int64, seek uint32) {
	p.mu.Lock()
	at := p.wrote
	switch seek {
	case seekRelative:
		at += offset
	case seekAbsolute:
		at = offset
	case seekRelativeOnRead:
		at = p.read + offset
	case seekRelativeEnd:
		at = p.read + int64(len(p.q)) + offset
	}
	if seek != seekRelative {
		p.missing -= at - p.wrote
	}
	end := at + int64(len(b))
	if end-p.read > int64(p.attr.maxlength) {
		p.mu.Unlock()
		p.c.send(message(cmdOverflow, invalidIndex).u32(p.index))
		return
	}
	p.wrote = end
	if at < p.read {
		b = b[min(p.read-at, int64(len(b))):]
		at = p.read
	}
	if rel := int(at - p.read); len(b) > 0 {
		if rel == len(p.q) {
			p.q = append(p.q, b...)
		} else {
			if n := rel + len(b); n > len(p.q) {
				fill := make([]byte, n-len(p.q))
				p.spec.encoding().Silence(fill)
				p.q = append(p.q, fill...)
			}
			copy(p.q[rel:], b)
		}
	}
	if p.prebuffering && len(p.q) >= int(p.attr.prebuf) {
		p.prebuffering = false
	}
	p.mu.Unlock()
}

// pull hands sound to the device (audio.Player).
func (p *playback) pull(dst []float32) int {
	frame, ch := p.spec.frame(), int(p.spec.channels)
	if p.corked || p.prebuffering && len(p.drains) == 0 {
		return 0
	}
	n := min(len(p.q)/frame, len(dst)/ch)
	if n == 0 {
		return 0
	}
	p.spec.encoding().Decode(dst[:n*ch], p.q[:n*frame])
	p.apply(dst[:n*ch], p.c.s.sink.Load())
	k := n * frame
	p.q = p.q[k:]
	p.read += int64(k)
	p.missing += int64(k)
	p.playingFor += uint64(k)
	return n
}

// tick runs after the device made progress: it asks for more data and
// notices when everything has been played.
func (p *playback) tick() {
	var msgs []*writer
	p.mu.Lock()
	dry := len(p.q) < p.spec.frame() && p.out != nil && p.out.Queued() == 0
	if dry {
		for _, tag := range p.drains {
			msgs = append(msgs, reply(tag))
		}
		drained := len(p.drains) > 0
		p.drains = nil
		if !p.corked && !p.idle {
			p.idle = true
			p.underrunFor, p.playingFor = 0, 0
			p.prebuffering = p.attr.prebuf > 0
			if !drained {
				msgs = append(msgs, message(cmdUnderflow, invalidIndex).u32(p.index).s64(p.read))
			}
		}
	} else if p.idle && p.playingFor > 0 {
		p.idle = false
		msgs = append(msgs, message(cmdStarted, invalidIndex).u32(p.index))
	}
	if !p.corked {
		if n := p.request(); n > 0 {
			msgs = append(msgs, message(cmdRequest, invalidIndex).u32(p.index).u32(n))
		}
	}
	p.mu.Unlock()
	for _, m := range msgs {
		p.c.send(m)
	}
}

func (p *playback) open() {
	out := p.c.s.Backend.Play(audio.Player{Format: p.format(), Lock: &p.mu, Pull: p.pull, Tick: p.tick})
	p.mu.Lock()
	p.out = out
	if !p.corked {
		out.Start()
	}
	p.mu.Unlock()
}

func (p *playback) flush() {
	p.missing += p.wrote - p.read
	p.wrote = p.read
	p.q = nil
	p.prebuffering = p.attr.prebuf > 0
	p.out.Flush()
}

func (p *playback) close() {
	p.out.Close()
	p.c.s.event(facSinkInput|evRemove, p.device)
}

// record is a stream a client records.
type record struct {
	stream
	buf     []byte
	wrote   int64 // bytes recorded
	pending int   // bytes sent to the client's connection but not taken
}

func (r *record) fixAttr(a bufferAttr, adjust bool) {
	frame := uint32(r.spec.frame())
	if a.maxlength == unset || a.maxlength > maxQueue {
		a.maxlength = maxQueue
	}
	a.maxlength = max(a.maxlength/frame*frame, frame)
	if a.fragsize == unset {
		a.fragsize = uint32(r.spec.bytes(250 * time.Millisecond))
	}
	a.fragsize = min(max(a.fragsize/frame*frame, frame), a.maxlength)
	r.attr = a
}

func (r *record) deviceLevel() *level {
	if r.monitor {
		return r.c.s.monitor.Load()
	}
	return r.c.s.source.Load()
}

// push takes sound from the device (audio.Recorder).
func (r *record) push(src []float32) {
	if r.corked {
		return
	}
	if cap(r.tmp) < len(src) {
		r.tmp = make([]float32, len(src))
	}
	x := r.tmp[:len(src)]
	copy(x, src)
	r.apply(x, r.deviceLevel())
	b := make([]byte, len(x)*r.spec.encoding().Size())
	r.spec.encoding().Encode(b, x)
	r.buf = append(r.buf, b...)
	r.wrote += int64(len(b))
	for frag := int(r.attr.fragsize); len(r.buf) >= frag; r.buf = r.buf[frag:] {
		if r.pending+frag > int(r.attr.maxlength) {
			continue // the client does not keep up
		}
		r.pending += frag
		r.c.enqueue(packet{b: append(descriptor(frag, r.index), r.buf[:frag]...), sent: func() {
			r.mu.Lock()
			r.pending -= frag
			r.mu.Unlock()
		}})
	}
}

func (r *record) open() {
	out := r.c.s.Backend.Record(audio.Recorder{Format: r.format(), Loopback: r.monitor, Lock: &r.mu, Push: r.push, Tick: func() {}})
	r.mu.Lock()
	r.out = out
	if !r.corked {
		out.Start()
	}
	r.mu.Unlock()
}

func (r *record) close() {
	r.out.Close()
	r.c.s.event(facSourceOutput|evRemove, r.device)
}

// Channel positions (pa_channel_position_t).

var speakers = map[byte]uint32{
	0: audio.FrontCenter, 1: audio.FrontLeft, 2: audio.FrontRight, 3: audio.FrontCenter, 4: audio.BackCenter,
	5: audio.BackLeft, 6: audio.BackRight, 7: audio.LFE, 8: audio.FrontLeftOf, 9: audio.FrontRightOf,
	10: audio.SideLeft, 11: audio.SideRight,
}

var positions = []string{
	"mono", "front-left", "front-right", "front-center", "rear-center", "rear-left", "rear-right", "lfe",
	"front-left-of-center", "front-right-of-center", "side-left", "side-right",
}

func positionName(p byte) string {
	if int(p) < len(positions) {
		return positions[p]
	}
	return "aux0"
}

func layout(cmap []byte) []uint32 {
	l := make([]uint32, len(cmap))
	for i, p := range cmap {
		l[i] = speakers[p]
	}
	return l
}

// defaultMap is PulseAudio's WAVEFORMATEX channel order.
func defaultMap(ch int) []byte {
	switch ch {
	case 1:
		return []byte{0}
	case 4:
		return []byte{1, 2, 5, 6}
	}
	return []byte{1, 2, 3, 7, 5, 6, 10, 11}[:ch]
}

// negotiate fills in what a client that sent format infos left out of the
// sample spec. Clients may give a value, a list or a range.
func negotiate(formats []formatInfo, spec *sampleSpec, cmap *[]byte) bool {
	for _, f := range formats {
		if f.encoding != encodingPCM {
			continue
		}
		pick := func(key string) any {
			var v any
			if json.Unmarshal([]byte(f.props[key]), &v) != nil {
				return nil
			}
			switch x := v.(type) {
			case []any:
				if len(x) > 0 {
					return x[0]
				}
				return nil
			case map[string]any:
				return x["max"]
			}
			return v
		}
		s := sampleSpec{format: 3, channels: 2, rate: 48000}
		if name, ok := pick("format.sample_format").(string); ok {
			for i, n := range formatNames {
				if strings.EqualFold(n, name) {
					s.format = uint8(i)
				}
			}
		}
		if v, ok := pick("format.rate").(float64); ok && v >= 1 {
			s.rate = uint32(min(v, 384000))
			if strings.HasPrefix(strings.TrimSpace(f.props["format.rate"]), "{") {
				s.rate = 48000
			}
		}
		if v, ok := pick("format.channels").(float64); ok && v >= 1 {
			s.channels = uint8(min(v, audio.MaxChannels))
			if strings.HasPrefix(strings.TrimSpace(f.props["format.channels"]), "{") {
				s.channels = 2
			}
		}
		m := defaultMap(int(s.channels))
		if names, ok := pick("format.channel_map").(string); ok {
			if l := strings.Split(names, ","); len(l) == int(s.channels) {
				for i, name := range l {
					for p, n := range positions {
						if n == name {
							m[i] = byte(p)
						}
					}
				}
			}
		}
		*spec, *cmap = s, m
		return true
	}
	return false
}
