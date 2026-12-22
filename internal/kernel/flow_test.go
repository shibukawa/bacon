package kernel

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestBursts(t *testing.T) {
	var mu sync.Mutex
	var got []Burst
	k := &Kernel{OnBurst: func(b Burst) { mu.Lock(); got = append(got, b); mu.Unlock() }}
	k.watchUntil.Store(int64(time.Since(watchEpoch) + time.Minute))
	s := &socket{k: k, family: AF_INET, incoming: true}

	// A request, the answer in two pieces close together, a pause, and a chunk.
	s.carried(false, make([]byte, 100), preciseNow())
	s.carried(true, make([]byte, 1000), preciseNow())
	s.carried(true, make([]byte, 2000), preciseNow())
	time.Sleep(3 * time.Duration(burstGap))
	s.carried(true, make([]byte, 30), preciseNow())
	waitBursts(&mu, &got, 3)

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("bursts: %+v", got)
	}
	in, out, chunk := got[0], got[1], got[2]
	if in.Out {
		in, out = out, in
	}
	if in.Out || in.Bytes != 100 || !out.Out || out.Bytes != 3000 || !chunk.Out || chunk.Bytes != 30 {
		t.Errorf("bursts: %+v", got)
	}
	if !in.Incoming || in.Shared || in.Conn == 0 || in.Conn != chunk.Conn || out.End < out.Start || chunk.Start-out.End < burstGap {
		t.Errorf("bursts: %+v", got)
	}

	// Nothing is recorded while the kernel is not watched.
	k.watchUntil.Store(0)
	s.carried(true, make([]byte, 5), preciseNow())
	time.Sleep(3 * time.Duration(burstGap))
	if len(got) != 3 {
		t.Errorf("not watched: %+v", got[3:])
	}
	k.watchUntil.Store(int64(time.Since(watchEpoch) + time.Minute))
	mu.Unlock()

	// HTTP/2 carries several requests at a time.
	h2 := &socket{k: k, family: AF_INET}
	h2.carried(true, []byte(http2Preface+http2Rest), preciseNow())
	h2.carried(false, make([]byte, 9), preciseNow())
	waitBursts(&mu, &got, 5)
	mu.Lock()
	if len(got) != 5 || !got[3].Shared || !got[4].Shared || got[3].Conn == in.Conn {
		t.Errorf("HTTP/2: %+v", got[3:])
	}
}

// waitBursts waits until n bursts were reported: each ends a while after its
// last bytes (burstGap), later on a slow or busy host.
func waitBursts[T any](mu *sync.Mutex, got *[]T, n int) {
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Duration(burstGap)) {
		mu.Lock()
		have := len(*got)
		mu.Unlock()
		if have >= n {
			break
		}
	}
}

func TestShared(t *testing.T) {
	hello := func(alpn string) []byte {
		return append([]byte{tlsHandshake, 3, 1, 0, 50, 1}, "\x00\x10\x00\x0e"+alpn...)
	}
	for b, want := range map[string]bool{
		http2Preface + http2Rest:            true,
		"GET / HTTP/1.1\r\n":                false,
		string(hello("\x02h2\x08http/1.1")): true,
		string(hello("\x08http/1.1")):       false,
		"\x00\x00\x00\x08\x04\xd2\x16\x2f":  false, // Postgres
	} {
		if got := isShared([]byte(b)); got != want {
			t.Errorf("%q: %v", b, got)
		}
	}
}

func TestTurns(t *testing.T) {
	var mu sync.Mutex
	var got []string
	k := &Kernel{OnBurst: func(b Burst) { mu.Lock(); got = append(got, fmt.Sprint(b.Out, b.Bytes)); mu.Unlock() }}
	k.watchUntil.Store(int64(time.Since(watchEpoch) + time.Minute))
	s := &socket{k: k, family: AF_INET}
	// Commands of Redis, one after the other at once.
	for range 2 {
		s.carried(true, make([]byte, 30), preciseNow())
		s.carried(true, make([]byte, 3), preciseNow())
		s.carried(false, make([]byte, 5), preciseNow())
	}
	// The last two end by their timers (pause), late on a busy host.
	waitBursts(&mu, &got, 4)
	mu.Lock()
	defer mu.Unlock()
	slices.Sort(got)
	if want := "[false 5 false 5 true 33 true 33]"; fmt.Sprint(got) != want {
		t.Errorf("got %v, want %s", got, want)
	}
}
