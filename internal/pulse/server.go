// Package pulse is a small PulseAudio server: it speaks the native protocol
// (version 32, without shared memory) and plays and records through an
// audio.Backend. It offers one sink and, if recording is allowed, a
// microphone source and the sink's monitor.
package pulse

import (
	"encoding/binary"
	"io"
	"math"
	"net"
	"sync"
	"sync/atomic"
)

const (
	protocolVersion = 32
	invalidIndex    = 0xFFFFFFFF
	maxPacket       = 16 << 20
	volumeNorm      = 0x10000
)

// Commands.
const (
	cmdError                  = 0
	cmdReply                  = 2
	cmdCreatePlaybackStream   = 3
	cmdDeletePlaybackStream   = 4
	cmdCreateRecordStream     = 5
	cmdDeleteRecordStream     = 6
	cmdAuth                   = 8
	cmdSetClientName          = 9
	cmdLookupSink             = 10
	cmdLookupSource           = 11
	cmdDrainPlaybackStream    = 12
	cmdStat                   = 13
	cmdGetPlaybackLatency     = 14
	cmdGetServerInfo          = 20
	cmdGetSinkInfo            = 21
	cmdGetSinkInfoList        = 22
	cmdGetSourceInfo          = 23
	cmdGetSourceInfoList      = 24
	cmdGetModuleInfo          = 25
	cmdGetModuleInfoList      = 26
	cmdGetClientInfo          = 27
	cmdGetClientInfoList      = 28
	cmdGetSinkInputInfo       = 29
	cmdGetSinkInputInfoList   = 30
	cmdGetSourceOutputInfo    = 31
	cmdGetSourceOutputList    = 32
	cmdGetSampleInfo          = 33
	cmdGetSampleInfoList      = 34
	cmdSubscribe              = 35
	cmdSetSinkVolume          = 36
	cmdSetSinkInputVolume     = 37
	cmdSetSourceVolume        = 38
	cmdSetSinkMute            = 39
	cmdSetSourceMute          = 40
	cmdCorkPlaybackStream     = 41
	cmdFlushPlaybackStream    = 42
	cmdTriggerPlaybackStream  = 43
	cmdSetDefaultSink         = 44
	cmdSetDefaultSource       = 45
	cmdSetPlaybackStreamName  = 46
	cmdSetRecordStreamName    = 47
	cmdKillSinkInput          = 49
	cmdKillSourceOutput       = 50
	cmdGetRecordLatency       = 57
	cmdCorkRecordStream       = 58
	cmdFlushRecordStream      = 59
	cmdPrebufPlaybackStream   = 60
	cmdRequest                = 61
	cmdOverflow               = 62
	cmdUnderflow              = 63
	cmdPlaybackStreamKilled   = 64
	cmdRecordStreamKilled     = 65
	cmdSubscribeEvent         = 66
	cmdMoveSinkInput          = 67
	cmdMoveSourceOutput       = 68
	cmdSetSinkInputMute       = 69
	cmdSuspendSink            = 70
	cmdSuspendSource          = 71
	cmdSetPlaybackBufferAttr  = 72
	cmdSetRecordBufferAttr    = 73
	cmdUpdatePlaybackRate     = 74
	cmdUpdateRecordRate       = 75
	cmdUpdateRecordProplist   = 80
	cmdUpdatePlaybackProplist = 81
	cmdUpdateClientProplist   = 82
	cmdRemoveRecordProplist   = 83
	cmdRemovePlaybackProplist = 84
	cmdRemoveClientProplist   = 85
	cmdStarted                = 86
	cmdExtension              = 87
	cmdGetCardInfo            = 88
	cmdGetCardInfoList        = 89
	cmdSetSourceOutputVolume  = 98
	cmdSetSourceOutputMute    = 99
)

// Error codes.
const (
	errAccess       = 1
	errInvalid      = 3
	errNoEntity     = 5
	errProtocol     = 7
	errKilled       = 12
	errVersion      = 17
	errNotSupported = 19
	errNoExtension  = 21
)

// Subscription events.
const (
	facSink         = 0
	facSource       = 1
	facSinkInput    = 2
	facSourceOutput = 3
	facClient       = 5
	evNew           = 0x00
	evChange        = 0x10
	evRemove        = 0x20
)

// Objects that always exist.
const (
	sinkName    = "bacon_output"
	monitorName = "bacon_output.monitor"
	sourceName  = "bacon_input"

	sinkIndex    = 0
	monitorIndex = 0
	sourceIndex  = 1
)

// level is a volume per channel, as PulseAudio counts it, and a mute switch.
type level struct {
	vol   []uint32
	muted bool
}

func fullLevel(ch int) *level {
	l := &level{vol: make([]uint32, ch)}
	for i := range l.vol {
		l.vol[i] = volumeNorm
	}
	return l
}

// gain returns the factor for channel c of ch.
func (l *level) gain(c, ch int) float32 {
	if l.muted || len(l.vol) == 0 {
		return 0
	}
	v := uint64(0)
	if len(l.vol) == ch {
		v = uint64(l.vol[c])
	} else {
		for _, x := range l.vol {
			v += uint64(x)
		}
		v /= uint64(len(l.vol))
	}
	if v == volumeNorm {
		return 1
	}
	return float32(math.Pow(float64(v)/volumeNorm, 3))
}

func (c *conn) command(cmd, tag uint32, r *reader) {
	if h := handlers[cmd]; !c.authorized && cmd != cmdAuth {
		c.fail(tag, errAccess)
	} else if h == nil {
		c.fail(tag, errNotSupported)
	} else {
		h(c, tag, r)
	}
}

// Server is one PulseAudio server. Set the fields before the first Serve.
type Server struct {
	Backend  Backend
	Record   bool // offer the microphone and the monitor
	Hostname string

	mu        sync.Mutex
	conns     map[*conn]struct{}
	nextIndex uint32
	sink      atomic.Pointer[level]
	source    atomic.Pointer[level]
	monitor   atomic.Pointer[level]
	once      sync.Once
}

func (s *Server) init() {
	s.once.Do(func() {
		s.conns = map[*conn]struct{}{}
		s.sink.Store(fullLevel(2))
		s.source.Store(fullLevel(2))
		s.monitor.Store(fullLevel(2))
	})
}

// index returns a number no other client or stream has.
func (s *Server) index() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextIndex++
	return s.nextIndex
}

// Serve speaks the protocol on nc until it is closed.
func (s *Server) Serve(nc net.Conn) {
	s.init()
	c := &conn{
		s: s, nc: nc, index: s.index(), props: proplist{},
		playback: map[uint32]*playback{}, record: map[uint32]*record{},
	}
	c.cond = sync.NewCond(&c.outMu)
	s.mu.Lock()
	s.conns[c] = struct{}{}
	s.mu.Unlock()
	go c.writeLoop()
	c.readLoop()
	nc.Close()
	c.outMu.Lock()
	c.closed = true
	c.outMu.Unlock()
	c.cond.Broadcast()
	s.mu.Lock()
	delete(s.conns, c)
	ps, rs := c.playback, c.record
	c.playback, c.record = map[uint32]*playback{}, map[uint32]*record{}
	s.mu.Unlock()
	for _, p := range ps {
		p.close()
	}
	for _, r := range rs {
		r.close()
	}
	if c.authorized {
		s.event(facClient|evRemove, c.index)
	}
}

// Close disconnects every client.
func (s *Server) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		c.nc.Close()
	}
}

// event tells subscribers about a change.
func (s *Server) event(ev, index uint32) {
	s.mu.Lock()
	var to []*conn
	for c := range s.conns {
		if c.mask&(1<<(ev&0xf)) != 0 {
			to = append(to, c)
		}
	}
	s.mu.Unlock()
	for _, c := range to {
		c.send(message(cmdSubscribeEvent, invalidIndex).u32(ev).u32(index))
	}
}

// conn is one client.
type conn struct {
	s          *Server
	nc         net.Conn
	index      uint32
	authorized bool

	// Guarded by s.mu.
	props    proplist
	mask     uint32
	playback map[uint32]*playback
	record   map[uint32]*record

	outMu  sync.Mutex
	cond   *sync.Cond
	out    []packet
	closed bool
}

type packet struct {
	b    []byte
	sent func() // optional
}

func message(cmd, tag uint32) *writer { return new(writer).u32(cmd).u32(tag) }
func reply(tag uint32) *writer        { return message(cmdReply, tag) }

func (c *conn) enqueue(p packet) {
	c.outMu.Lock()
	if !c.closed {
		c.out = append(c.out, p)
	}
	c.outMu.Unlock()
	c.cond.Signal()
}

func descriptor(length int, channel uint32) []byte {
	b := make([]byte, 20, 20+length)
	binary.BigEndian.PutUint32(b, uint32(length))
	binary.BigEndian.PutUint32(b[4:], channel)
	return b
}

func (c *conn) send(w *writer) {
	c.enqueue(packet{b: append(descriptor(len(w.b), invalidIndex), w.b...)})
}

func (c *conn) ack(tag uint32)        { c.send(reply(tag)) }
func (c *conn) fail(tag, code uint32) { c.send(message(cmdError, tag).u32(code)) }

func (c *conn) writeLoop() {
	for {
		c.outMu.Lock()
		for len(c.out) == 0 && !c.closed {
			c.cond.Wait()
		}
		if c.closed {
			c.outMu.Unlock()
			return
		}
		out := c.out
		c.out = nil
		c.outMu.Unlock()
		for _, p := range out {
			if _, err := c.nc.Write(p.b); err != nil {
				c.nc.Close()
				return
			}
			if p.sent != nil {
				p.sent()
			}
		}
	}
}

func (c *conn) readLoop() {
	var h [20]byte
	for {
		if _, err := io.ReadFull(c.nc, h[:]); err != nil {
			return
		}
		length := binary.BigEndian.Uint32(h[0:])
		channel := binary.BigEndian.Uint32(h[4:])
		offset := int64(binary.BigEndian.Uint64(h[8:]))
		flags := binary.BigEndian.Uint32(h[16:])
		// Shared memory is never negotiated, so only the seek mode may be set.
		if length > maxPacket || flags&^0xff != 0 {
			return
		}
		b := make([]byte, length)
		if _, err := io.ReadFull(c.nc, b); err != nil {
			return
		}
		if channel != invalidIndex {
			c.s.mu.Lock()
			p := c.playback[channel]
			c.s.mu.Unlock()
			if p != nil && c.authorized {
				p.write(b, offset, flags&0xff)
			}
			continue
		}
		r := &reader{b: b}
		cmd, tag := r.u32(), r.u32()
		if r.err != nil {
			return
		}
		c.command(cmd, tag, r)
		if r.err != nil {
			c.fail(tag, errProtocol)
			return
		}
	}
}
