package pulse

import (
	"math"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/audio"
)

// TestLinuxHost connects the Linux backend of package audio, a client of
// PulseAudio, to this server.
func TestLinuxHost(t *testing.T) {
	b := &fakeBackend{}
	srv := &Server{Backend: b, Record: true}
	sock := filepath.Join(t.TempDir(), "native")
	listen := func() net.Listener {
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go srv.Serve(c)
			}
		}()
		return ln
	}
	defer listen().Close()
	t.Setenv("PULSE_SERVER", "{0123}tcp:nowhere unix:"+sock)
	h := &audio.Host{Logf: t.Errorf}

	var mu sync.Mutex
	const total = 12000
	pos, ticks := 0, 0
	p := h.Play(audio.Player{Format: audio.Format{Rate: 48000, Channels: 2}, Lock: &mu, Tick: func() { mu.Lock(); ticks++; mu.Unlock() },
		Pull: func(dst []float32) int {
			n := min(len(dst)/2, total-pos)
			for i := range n {
				pos++
				dst[2*i], dst[2*i+1] = float32(pos)/total, -float32(pos)/total
			}
			return n
		}})
	mu.Lock()
	p.Start()
	mu.Unlock()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		mu.Lock()
		done := pos == total && p.Queued() == 0
		mu.Unlock()
		if done {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("%d of %d frames, %d queued", pos, total, p.Queued())
		}
	}
	mu.Lock()
	p.Flush()
	p.Stop()
	mu.Unlock()
	p.Close()
	b.mu.Lock()
	played := b.played
	b.mu.Unlock()
	if len(played) != 2*total || ticks == 0 {
		t.Fatalf("%d samples played, want %d; %d ticks", len(played), 2*total, ticks)
	}
	for i := range total {
		want := float64(i+1) / total
		if math.Abs(float64(played[2*i])-want) > 1e-4 || math.Abs(float64(played[2*i+1])+want) > 1e-4 {
			t.Fatalf("frame %d is %v, want %v", i, played[2*i:2*i+2], want)
		}
	}

	var rmu sync.Mutex
	var rec []float32
	r := h.Record(audio.Recorder{Format: audio.Format{Rate: 48000, Channels: 1}, Lock: &rmu, Tick: func() {},
		Push: func(src []float32) { rec = append(rec, src...) }})
	rmu.Lock()
	r.Start()
	rmu.Unlock()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		rmu.Lock()
		n := len(rec)
		rmu.Unlock()
		if n >= 4800 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("recorded %d frames", n)
		}
	}
	r.Close()
}
