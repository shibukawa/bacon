package pulse

import (
	"encoding/binary"
	"io"
	"math"
	"math/rand"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/audio"
)

// fakeBackend runs streams without a device, faster than real time.
type fakeBackend struct {
	mu     sync.Mutex
	played []float32
}

type fakeStream struct {
	running bool
	lock    sync.Locker
	stop    chan struct{}
	done    chan struct{}
}

func (s *fakeStream) Start()       { s.running = true }
func (s *fakeStream) Stop()        { s.running = false }
func (s *fakeStream) Flush()       {}
func (s *fakeStream) Queued() int  { return 0 }
func (s *fakeStream) Latency() int { return 0 }
func (s *fakeStream) Close()       { close(s.stop); <-s.done }

func newFake(lock sync.Locker, step, tick func()) *fakeStream {
	s := &fakeStream{lock: lock, stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		for {
			select {
			case <-s.stop:
				return
			case <-time.After(time.Millisecond):
			}
			lock.Lock()
			if s.running {
				step()
			}
			lock.Unlock()
			tick()
		}
	}()
	return s
}

func (b *fakeBackend) Play(p audio.Player) audio.Stream {
	buf := make([]float32, 480*p.Format.Channels)
	return newFake(p.Lock, func() {
		n := p.Pull(buf)
		b.mu.Lock()
		b.played = append(b.played, buf[:n*p.Format.Channels]...)
		b.mu.Unlock()
	}, p.Tick)
}

func (b *fakeBackend) Record(r audio.Recorder) audio.Stream {
	buf := make([]float32, 480*r.Format.Channels)
	for i := range buf {
		buf[i] = 0.5
	}
	return newFake(r.Lock, func() { r.Push(append([]float32(nil), buf...)) }, r.Tick)
}

type client struct {
	t  *testing.T
	nc net.Conn
}

func dial(t *testing.T, s *Server) *client {
	a, b := net.Pipe()
	go s.Serve(b)
	t.Cleanup(func() { a.Close() })
	a.SetDeadline(time.Now().Add(20 * time.Second))
	return &client{t, a}
}

func (c *client) sendData(channel uint32, b []byte) {
	if _, err := c.nc.Write(append(descriptor(len(b), channel), b...)); err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) send(w *writer) { c.sendData(invalidIndex, w.b) }

func (c *client) recv() (channel uint32, b []byte) {
	var d [20]byte
	if _, err := io.ReadFull(c.nc, d[:]); err != nil {
		c.t.Fatal(err)
	}
	b = make([]byte, binary.BigEndian.Uint32(d[:]))
	if _, err := io.ReadFull(c.nc, b); err != nil {
		c.t.Fatal(err)
	}
	return binary.BigEndian.Uint32(d[4:]), b
}

// wait reads until the answer to tag and returns its command and body.
func (c *client) wait(tag uint32) (uint32, *reader) {
	for {
		ch, b := c.recv()
		if ch != invalidIndex {
			continue
		}
		r := &reader{b: b}
		if cmd, got := r.u32(), r.u32(); got == tag && (cmd == cmdReply || cmd == cmdError) {
			return cmd, r
		}
	}
}

func (c *client) login() {
	c.send(message(cmdAuth, 1).u32(protocolVersion).arbitrary(make([]byte, 256)))
	if cmd, r := c.wait(1); cmd != cmdReply || r.u32() != protocolVersion {
		c.t.Fatal("not authorized")
	}
	c.send(message(cmdSetClientName, 2).props(proplist{"application.name": "test"}))
	c.wait(2)
}

var testSpec = sampleSpec{format: 3, channels: 2, rate: 48000} // S16LE

func playMessage(tag uint32) *writer {
	w := message(cmdCreatePlaybackStream, tag).spec(testSpec).chmap(defaultMap(2)).u32(invalidIndex).null().
		u32(invalidIndex).boolean(false).u32(invalidIndex).u32(invalidIndex).u32(invalidIndex).u32(0).
		cvolume([]uint32{volumeNorm, volumeNorm})
	for i := 0; i < 9; i++ {
		w.boolean(false)
	}
	w.props(proplist{"media.name": "song"})
	for i := 0; i < 7; i++ {
		w.boolean(false)
	}
	return w.u8(0)
}

func TestPlayAndDrain(t *testing.T) {
	b := &fakeBackend{}
	s := &Server{Backend: b}
	c := dial(t, s)
	c.login()
	c.send(playMessage(3))
	cmd, r := c.wait(3)
	if cmd != cmdReply {
		t.Fatal("no stream")
	}
	index := r.u32()
	const frames = 4800
	pcm := make([]byte, 0, frames*4)
	for i := 0; i < frames; i++ {
		v := uint16(int16(i))
		pcm = binary.LittleEndian.AppendUint16(pcm, v)
		pcm = binary.LittleEndian.AppendUint16(pcm, -v)
	}
	c.sendData(index, pcm)
	c.send(message(cmdDrainPlaybackStream, 4).u32(index))
	if cmd, _ := c.wait(4); cmd != cmdReply {
		t.Fatal("drain failed")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.played) != frames*2 {
		t.Fatalf("played %d samples", len(b.played))
	}
	for i := 0; i < frames; i++ {
		if want := float32(i) / 32768; b.played[2*i] != want || b.played[2*i+1] != -want {
			t.Fatalf("frame %d: %v %v", i, b.played[2*i], b.played[2*i+1])
		}
	}
}

func TestRecordNeedsPermission(t *testing.T) {
	rec := func(tag uint32) *writer {
		w := message(cmdCreateRecordStream, tag).spec(testSpec).chmap(defaultMap(2)).u32(invalidIndex).null().
			u32(invalidIndex).boolean(false).u32(invalidIndex)
		for i := 0; i < 9; i++ {
			w.boolean(false)
		}
		w.props(proplist{}).u32(invalidIndex).boolean(false).boolean(false).boolean(false).u8(0).
			cvolume([]uint32{volumeNorm, volumeNorm})
		for i := 0; i < 5; i++ {
			w.boolean(false)
		}
		return w
	}
	c := dial(t, &Server{Backend: &fakeBackend{}})
	c.login()
	c.send(rec(3))
	if cmd, _ := c.wait(3); cmd != cmdError {
		t.Error("recording without permission")
	}
	c = dial(t, &Server{Backend: &fakeBackend{}, Record: true})
	c.login()
	c.send(rec(3))
	if cmd, _ := c.wait(3); cmd != cmdReply {
		t.Fatal("no recording stream")
	}
	for {
		ch, b := c.recv()
		if ch == invalidIndex {
			continue
		}
		if v := int16(binary.LittleEndian.Uint16(b)); math.Abs(float64(v)-16384) > 1 {
			t.Errorf("sample %d", v)
		}
		return
	}
}

func TestNeedsAuth(t *testing.T) {
	c := dial(t, &Server{Backend: &fakeBackend{}})
	c.send(message(cmdGetServerInfo, 7))
	if cmd, r := c.wait(7); cmd != cmdError || r.u32() != errAccess {
		t.Error("answered without authentication")
	}
}

// Clients are not trusted: no message may bring the server, and with it the
// host process, down.
func TestRandomCommands(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	s := &Server{Backend: &fakeBackend{}, Record: true}
	random := func(w *writer) {
		switch rnd.Intn(9) {
		case 0, 1, 2:
			w.u32([]uint32{0, 1, 2, 3, 4, 5, invalidIndex, rnd.Uint32()}[rnd.Intn(8)])
		case 3:
			w.boolean(rnd.Intn(2) == 0)
		case 4:
			w.null()
		case 5:
			w.str(sinkName)
		case 6:
			w.props(proplist{"a": "b"})
		case 7:
			w.cvolume(make([]uint32, rnd.Intn(4)))
		case 8:
			w.s64(int64(rnd.Uint64()))
		}
	}
	for round := 0; round < 100; round++ {
		c := dial(t, s)
		go io.Copy(io.Discard, c.nc)
		put := func(channel uint32, b []byte) bool {
			_, err := c.nc.Write(append(descriptor(len(b), channel), b...))
			return err == nil
		}
		put(invalidIndex, message(cmdAuth, 1).u32(protocolVersion).arbitrary(make([]byte, 256)).b)
		put(invalidIndex, message(cmdSetClientName, 2).props(proplist{}).b)
		for i := 0; i < 40; i++ {
			w := playMessage(3)
			switch rnd.Intn(4) {
			case 0: // a valid message with damage
				w.b[10+rnd.Intn(len(w.b)-10)] = byte(rnd.Intn(256))
			case 1:
			default:
				w = message(uint32(rnd.Intn(100)), 5)
				for n := rnd.Intn(6); n > 0; n-- {
					random(w)
				}
			}
			if !put(invalidIndex, w.b) || !put(uint32(rnd.Intn(8)), make([]byte, rnd.Intn(5000))) {
				break // the server may hang up
			}
		}
		c.nc.Close()
	}
	c := dial(t, s)
	c.login() // still alive
}

func (w *writer) arbitrary(b []byte) *writer {
	w.b = append(w.b, 'x')
	w.raw32(uint32(len(b)))
	w.b = append(w.b, b...)
	return w
}
