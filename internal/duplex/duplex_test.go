package duplex

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

func TestHalfClose(t *testing.T) {
	a, b := Pipe("x")
	in := bytes.Repeat([]byte("0123456789"), 100_000) // more than the buffer
	go func() {
		got, _ := io.ReadAll(b)
		b.Write(got)
		b.Close()
	}()
	go func() {
		a.Write(in)
		a.CloseWrite()
	}()
	got, err := io.ReadAll(a)
	if err != nil || !bytes.Equal(got, in) {
		t.Fatalf("%d bytes, %v", len(got), err)
	}
	if _, err := a.Write(nil); !errors.Is(err, net.ErrClosed) {
		t.Error("write after CloseWrite:", err)
	}
}

func TestDeadlineAndClose(t *testing.T) {
	a, b := Pipe("x")
	read := func() error { _, err := a.Read(make([]byte, 1)); return err }
	a.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
	if err := read(); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error("deadline:", err)
	}
	a.SetReadDeadline(time.Time{})
	done := make(chan error)
	go func() { done <- read() }()
	// net/http ends a pending read like this when a connection is hijacked.
	a.SetReadDeadline(time.Unix(1, 0))
	if err := <-done; !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error("deadline in the past:", err)
	}
	a.SetReadDeadline(time.Time{})
	go func() { done <- read() }()
	a.Close()
	if err := <-done; !errors.Is(err, net.ErrClosed) {
		t.Error("closed while reading:", err)
	}
	if _, err := b.Write([]byte("x")); err == nil {
		t.Error("write to a closed end")
	}
	if _, err := b.Read(make([]byte, 1)); err != io.EOF {
		t.Error("read from a closed end:", err)
	}
}
