//go:build cgo

package audio

import (
	"math"
	"os"
	"sync"
	"testing"
	"time"
)

// TestHostPlay plays a faint tone on the default device and checks that Core
// Audio takes it in real time. It makes sound, so it only runs with
// BACON_TEST_AUDIO=1.
func TestHostPlay(t *testing.T) {
	if os.Getenv("BACON_TEST_AUDIO") == "" {
		t.Skip("set BACON_TEST_AUDIO=1 to use the sound card")
	}
	const rate, freq, amp = 44100, 1000, 0.01
	h := &Host{Logf: t.Logf}
	var mu sync.Mutex
	pos := 0
	// 5.1, given in another order than Core Audio's, so that it is permuted.
	layout := []uint32{FrontLeft, FrontRight, LFE, FrontCenter, BackLeft, BackRight}
	p := h.Play(Player{Format: Format{Rate: rate, Channels: 6, Layout: layout}, Lock: &mu, Pull: func(dst []float32) int {
		for i := 0; i < len(dst); i += 6 {
			v := float32(amp * math.Sin(2*math.Pi*freq*float64(pos)/rate))
			dst[i], dst[i+1], dst[i+2], dst[i+3], dst[i+4], dst[i+5] = v, v, 0, 0, 0, 0
			pos++
		}
		return len(dst) / 6
	}})
	defer p.Close()
	mu.Lock()
	p.Start()
	mu.Unlock()
	time.Sleep(1500 * time.Millisecond)
	mu.Lock()
	played, queued, latency := pos, p.Queued(), p.Latency()
	p.Stop()
	mu.Unlock()
	t.Logf("played %d frames (%d queued, latency %d)", played, queued, latency)
	if played < rate || played > rate*2 {
		t.Errorf("played %d frames in 1.5 s", played)
	}
	if queued <= 0 || queued > rate/10 {
		t.Errorf("%d frames queued", queued)
	}
	// Stopped, it takes nothing more.
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	after := pos
	mu.Unlock()
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if pos != after {
		t.Errorf("took %d frames while stopped", pos-after)
	}
}

// TestHostRecord records the microphone and checks that it comes in real
// time. macOS must have allowed the terminal to use it.
func TestHostRecord(t *testing.T) {
	if os.Getenv("BACON_TEST_AUDIO") == "" {
		t.Skip("set BACON_TEST_AUDIO=1 to use the sound card")
	}
	if micAccess() != micAllowed {
		t.Skip("the microphone is not allowed (yet) for this terminal")
	}
	h := &Host{Logf: t.Logf}
	var mu sync.Mutex
	got := 0
	r := h.Record(Recorder{Format: Format{Rate: 16000, Channels: 1}, Lock: &mu, Push: func(src []float32) {
		got += len(src)
	}})
	defer r.Close()
	mu.Lock()
	r.Start()
	mu.Unlock()
	time.Sleep(1500 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	t.Logf("recorded %d frames (latency %d)", got, r.Latency())
	if got < 16000 || got > 32000 {
		t.Errorf("recorded %d frames in 1.5 s", got)
	}
}

// TestHostLoopbackSilent checks that recording what the host plays, which is
// not done yet, still runs in real time.
func TestHostLoopbackSilent(t *testing.T) {
	h := &Host{}
	var mu sync.Mutex
	got := 0
	r := h.Record(Recorder{Format: Format{Rate: 48000, Channels: 2}, Loopback: true, Lock: &mu, Push: func(src []float32) {
		got += len(src) / 2
	}})
	defer r.Close()
	mu.Lock()
	r.Start()
	mu.Unlock()
	time.Sleep(500 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if got < 12000 || got > 36000 {
		t.Errorf("recorded %d frames in 0.5 s", got)
	}
}
