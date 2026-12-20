package audio

import (
	"encoding/binary"
	"io"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// fakePipeWire is a sound server that plays in whole periods, as PipeWire
// does: what is less than a period stays in the stream until more comes or
// the client drains the stream.
type fakePipeWire struct {
	period int // bytes

	mu             sync.Mutex
	written, read  int64
	corked         bool
	drain          uint32 // tag of the drain without an answer
	drains, played int
}

func (f *fakePipeWire) serve(t *testing.T, nc net.Conn) {
	defer nc.Close()
	var wmu sync.Mutex
	send := func(channel uint32, b []byte) {
		h := make([]byte, 20, 20+len(b))
		binary.BigEndian.PutUint32(h, uint32(len(b)))
		binary.BigEndian.PutUint32(h[4:], channel)
		wmu.Lock()
		nc.Write(append(h, b...))
		wmu.Unlock()
	}
	reply := func(tag uint32, w *pulseWriter) {
		b := new(pulseWriter).u32(pulseReply).u32(tag).b
		if w != nil {
			b = append(b, w.b...)
		}
		send(pulseInvalid, b)
	}
	request := func(n int) {
		send(pulseInvalid, new(pulseWriter).u32(pulseRequest).u32(pulseInvalid).u32(0).u32(uint32(n)).b)
	}

	quit := make(chan struct{})
	defer close(quit)
	go func() { // the clock of the device
		for {
			select {
			case <-quit:
				return
			case <-time.After(2 * time.Millisecond):
			}
			f.mu.Lock()
			n := 0
			if !f.corked {
				if f.written-f.read >= int64(f.period) {
					n = f.period
				} else if f.drain != 0 {
					n = int(f.written - f.read)
				}
			}
			f.read += int64(n)
			f.played += n
			drain := uint32(0)
			if f.drain != 0 && f.read == f.written {
				drain, f.drain = f.drain, 0
			}
			f.mu.Unlock()
			if n > 0 {
				request(n)
			}
			if drain != 0 {
				reply(drain, nil)
			}
		}
	}()

	var h [20]byte
	for {
		if _, err := io.ReadFull(nc, h[:]); err != nil {
			return
		}
		b := make([]byte, binary.BigEndian.Uint32(h[:]))
		if _, err := io.ReadFull(nc, b); err != nil {
			return
		}
		if binary.BigEndian.Uint32(h[4:]) != pulseInvalid {
			f.mu.Lock()
			f.written += int64(len(b))
			f.mu.Unlock()
			continue
		}
		r := &pulseReader{b: b}
		cmd, tag := r.u32(), r.u32()
		switch cmd {
		case pulseAuth:
			reply(tag, new(pulseWriter).u32(pulseVersion))
		case pulseSetClientName:
			reply(tag, new(pulseWriter).u32(0))
		case pulseCreatePlayback:
			reply(tag, new(pulseWriter).u32(0).u32(0).u32(uint32(2*f.period)))
		case pulseCorkPlayback:
			r.u32()
			f.mu.Lock()
			f.corked = r.take(1)[0] == '1'
			f.mu.Unlock()
			reply(tag, nil)
		case pulseFlushPlayback:
			f.mu.Lock()
			f.written = f.read
			f.mu.Unlock()
			reply(tag, nil)
		case pulseDrainPlayback:
			f.mu.Lock()
			f.drain = tag
			f.drains++
			f.mu.Unlock()
		case pulsePlaybackLatency:
			f.mu.Lock()
			w := new(pulseWriter)
			w.b = append(w.b, 'U', 0, 0, 0, 0, 0, 0, 0, 0, 'U', 0, 0, 0, 0, 0, 0, 0, 0, '0')
			w.b = append(w.b, 'T', 0, 0, 0, 0, 0, 0, 0, 0, 'T', 0, 0, 0, 0, 0, 0, 0, 0)
			w.b = binary.BigEndian.AppendUint64(append(w.b, 'r'), uint64(f.written))
			w.b = binary.BigEndian.AppendUint64(append(w.b, 'r'), uint64(f.read))
			f.mu.Unlock()
			reply(tag, w)
		default:
			t.Errorf("unexpected command %d", cmd)
		}
	}
}

// TestPulseTail plays a sound that does not end on a period of the server.
// Its end must be played too, and Queued must reach 0, or the client in the
// container that drains its stream waits forever.
func TestPulseTail(t *testing.T) {
	const rate, ch = 48000, 2
	f := &fakePipeWire{period: 1024 * 4 * ch}
	sock := filepath.Join(t.TempDir(), "native")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(t, nc)
		}
	}()
	t.Setenv("PULSE_SERVER", "unix:"+sock)

	var mu sync.Mutex
	pos, limit := 0, 5000 // not a multiple of the period
	p := (&Host{Logf: t.Errorf}).Play(Player{Format: Format{Rate: rate, Channels: ch}, Lock: &mu, Tick: func() {},
		Pull: func(dst []float32) int {
			n := min(len(dst)/ch, limit-pos)
			clear(dst[:n*ch])
			pos += n
			return n
		}})
	defer p.Close()
	wait := func() {
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			mu.Lock()
			done := pos == limit && p.Queued() == 0
			mu.Unlock()
			if done {
				return
			}
			if time.Now().After(end) {
				mu.Lock()
				defer mu.Unlock()
				t.Fatalf("%d of %d frames, %d queued", pos, limit, p.Queued())
			}
		}
	}
	mu.Lock()
	p.Start()
	mu.Unlock()
	wait()
	// The stream goes on after a drain.
	mu.Lock()
	limit += 3000
	mu.Unlock()
	wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.played != limit*4*ch || f.drains == 0 {
		t.Fatalf("%d bytes played, want %d; %d drains", f.played, limit*4*ch, f.drains)
	}
}
