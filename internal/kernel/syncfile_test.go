package kernel

import (
	"testing"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

func TestMergeFences(t *testing.T) {
	a, b := &gpuFence{kind: fenceGPU}, &gpuFence{kind: fenceKMS}
	m := mergeFences(nil, a, b)
	if n := len(mergeFences(nil, m, a).fences()); n != 2 {
		t.Fatalf("merging a fence again keeps %d fences, want 2", n)
	}
	a.at.Store(100)
	a.signal()
	time.Sleep(10 * time.Millisecond)
	if m.signaled.Load() {
		t.Fatal("signaled with one of two fences")
	}
	b.at.Store(200)
	b.signal()
	done := make(chan struct{})
	go func() { m.wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	if !m.signaled.Load() || m.at.Load() != 200 {
		t.Fatalf("signaled %v at %d, want at 200 (the later)", m.signaled.Load(), m.at.Load())
	}
	if !mergeFences(nil, a, b).signaled.Load() {
		t.Fatal("a merge of signaled fences waits")
	}
}

func TestSyncFileInfo(t *testing.T) {
	a, b := &gpuFence{kind: fenceGPU}, &gpuFence{kind: fenceKMS}
	a.at.Store(1234)
	a.signal()
	m := mergeFences(nil, a, b)
	copy(m.name[:], "merged")

	hdr := make([]byte, syncFileInfoSize)
	if e, err := m.info(hdr); err != nil || e != nil {
		t.Fatalf("count: %v, %d bytes", err, len(e))
	}
	if n, st := le.Uint32(hdr[40:]), le.Uint32(hdr[32:]); n != 2 || st != 0 {
		t.Fatalf("num_fences %d status %d, want 2 and 0 (active)", n, st)
	}
	if string(hdr[:6]) != "merged" {
		t.Fatalf("name %q", hdr[:32])
	}

	le.PutUint32(hdr[40:], 1)
	if _, err := m.info(hdr); err != EINVAL {
		t.Fatalf("too little room: %v, want EINVAL", err)
	}
	le.PutUint32(hdr[40:], 2)
	e, err := m.info(hdr)
	if err != nil || len(e) != 2*syncFenceInfoSize {
		t.Fatalf("describe: %v, %d bytes", err, len(e))
	}
	if st, ts := le.Uint32(e[64:]), le.Uint64(e[72:]); st != 1 || ts != 1234 {
		t.Fatalf("first fence: status %d at %d, want 1 at 1234", st, ts)
	}
	if st := le.Uint32(e[syncFenceInfoSize+64:]); st != 0 {
		t.Fatalf("second fence: status %d, want 0", st)
	}
	if got := string(e[32:42]); got != "virtio_gpu" {
		t.Fatalf("driver %q", got)
	}
	le.PutUint32(hdr[36:], 1)
	if _, err := m.info(hdr); err != EINVAL {
		t.Fatalf("flags: %v, want EINVAL", err)
	}
}
