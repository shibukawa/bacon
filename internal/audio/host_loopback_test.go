//go:build windows || linux

package audio

import (
	"math"
	"os"
	"sync"
	"testing"
	"time"
)

// TestHostLoopback plays a faint tone on the default device and records it
// back. It makes sound, so it only runs with BACON_TEST_AUDIO=1.
func TestHostLoopback(t *testing.T) {
	if os.Getenv("BACON_TEST_AUDIO") == "" {
		t.Skip("set BACON_TEST_AUDIO=1 to use the sound card")
	}
	const rate, freq, amp = 44100, 1000, 0.02
	h := &Host{Logf: t.Logf}
	var mu sync.Mutex
	pos := 0
	p := h.Play(Player{Format: Format{Rate: rate, Channels: 2}, Lock: &mu, Tick: func() {}, Pull: func(dst []float32) int {
		for i := 0; i < len(dst); i += 2 {
			v := float32(amp * math.Sin(2*math.Pi*freq*float64(pos)/rate))
			dst[i], dst[i+1] = v, v
			pos++
		}
		return len(dst) / 2
	}})
	defer p.Close()
	var rmu sync.Mutex
	var rec []float32
	r := h.Record(Recorder{Format: Format{Rate: 48000, Channels: 1}, Loopback: true, Lock: &rmu, Tick: func() {}, Push: func(src []float32) {
		rec = append(rec, src...)
	}})
	defer r.Close()
	rmu.Lock()
	r.Start()
	rmu.Unlock()
	mu.Lock()
	p.Start()
	mu.Unlock()
	time.Sleep(1500 * time.Millisecond)
	mu.Lock()
	played, queued := pos, p.Queued()
	mu.Unlock()
	rmu.Lock()
	defer rmu.Unlock()
	t.Logf("played %d frames (%d queued, latency %d), recorded %d", played, queued, p.Latency(), len(rec))
	if played < rate || played > rate*2 {
		t.Errorf("played %d frames in 1.5 s", played)
	}
	if len(rec) < 48000 {
		t.Fatalf("recorded only %d frames", len(rec))
	}
	tail := rec[len(rec)-24000:]
	on, off := goertzel(tail, freq, 48000), goertzel(tail, 1700, 48000)
	t.Logf("level at %d Hz: %.4f, at 1700 Hz: %.4f", freq, on, off)
	if on < 10*off || on == 0 {
		t.Error("the tone did not come back")
	}
}

// goertzel returns the amplitude of one frequency.
func goertzel(x []float32, freq, rate float64) float64 {
	var re, im float64
	for i, v := range x {
		s, c := math.Sincos(2 * math.Pi * freq * float64(i) / rate)
		re += float64(v) * c
		im += float64(v) * s
	}
	return 2 * math.Hypot(re, im) / float64(len(x))
}
