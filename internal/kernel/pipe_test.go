package kernel

import (
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
)

// TestPipeStreaming: a writer streams after a few quick writes, until it
// does anything else, blocks, or another thread writes: only then may a
// reader wait for more (pipe.coalesce).
func TestPipeStreaming(t *testing.T) {
	r, w := newPipeFiles()
	p := w.Ops.(*pipeEnd).p
	f := NewFile(fileBase{}, nil, O_WRONLY|O_NONBLOCK, "")
	writer := &Thread{P: &Process{}}
	other := &Thread{P: &Process{}}
	write := func(th *Thread) {
		t.Helper()
		if _, err := w.Ops.Write(th, f, []byte("line\n")); err != nil {
			t.Fatal(err)
		}
	}
	streaming := func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.streaming()
	}
	write(writer)
	write(writer)
	if streaming() {
		t.Fatal("streaming after two writes")
	}
	// The writes must come within streamGap of each other, which they do not
	// if the host runs something else in between: try again then.
	stream := func() {
		t.Helper()
		for range 100 {
			writer.stopStream()
			for range streamWrites {
				write(writer)
			}
			if streaming() {
				return
			}
		}
		t.Fatal("not streaming after three quick writes")
	}
	stream()
	writer.stopStream() // e.g. a read of the answer
	if streaming() {
		t.Fatal("still streaming after the writer did something else")
	}
	stream()
	writer.blocks.Add(1)
	if streaming() {
		t.Fatal("still streaming after the writer blocked")
	}
	stream()
	write(other)
	if streaming() {
		t.Fatal("streaming after a write of another thread")
	}
	// A reader that asks for no more than there is never waits.
	b := make([]byte, 5)
	if n, err := r.Ops.Read(writer, NewFile(fileBase{}, nil, O_RDONLY, ""), b); n != 5 || err != nil {
		t.Fatalf("read %d, %v", n, err)
	}
}
