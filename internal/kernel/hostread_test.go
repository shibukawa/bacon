package kernel

import (
	"bytes"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// tcpPair returns both ends of a TCP connection over loopback.
func tcpPair(t *testing.T) (*net.TCPConn, *net.TCPConn) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	acc := make(chan net.Conn, 1)
	go func() {
		c, _ := l.Accept()
		acc <- c
	}()
	a, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	b := <-acc
	if b == nil {
		t.Fatal("accept failed")
	}
	t.Cleanup(func() { a.Close(); b.Close() })
	return a.(*net.TCPConn), b.(*net.TCPConn)
}

// readAll reads r until it fails, giving back each buffer.
func readAll(r *hostReader) ([]byte, error) {
	var got []byte
	for {
		b, n, err := r.read()
		if n > 0 {
			got = append(got, (*b)[:n]...)
		}
		r.done(b)
		if err != nil {
			return got, err
		}
	}
}

func TestHostReaderStream(t *testing.T) {
	a, b := tcpPair(t)
	r := newHostReader(b)
	defer r.close()
	if r.raw == nil && r.own == nil {
		t.Fatal("no way to read")
	}
	want := make([]byte, 4<<20)
	for i := range want {
		want[i] = byte(i * 7)
	}
	go func() {
		// In pieces with pauses, so that the reader both finds data
		// and waits for it.
		for off := 0; off < len(want); off += 300 << 10 {
			a.Write(want[off:min(off+300<<10, len(want))])
			time.Sleep(time.Millisecond)
		}
		a.CloseWrite()
	}()
	got, err := readAll(r)
	if err != io.EOF {
		t.Fatalf("end: %v, want EOF", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %d bytes, not the %d sent", len(got), len(want))
	}
}

func TestHostReaderReset(t *testing.T) {
	a, b := tcpPair(t)
	r := newHostReader(b)
	defer r.close()
	a.Write([]byte("x"))
	a.SetLinger(0)
	time.Sleep(50 * time.Millisecond) // the byte is there before the reset
	a.Close()
	_, err := readAll(r)
	if err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("end: %v, want a reset", err)
	}
}

func TestHostReaderClose(t *testing.T) {
	_, b := tcpPair(t)
	r := newHostReader(b)
	defer r.close()
	done := make(chan error, 1)
	go func() {
		_, err := readAll(r)
		done <- err
	}()
	time.Sleep(50 * time.Millisecond) // waiting for data now
	b.Close()
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("end: %v, want net.ErrClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a read went on after Close")
	}
}

// TestHostReaderIdle: a connection that waits for data holds no buffer
// where the host can say when it is readable.
func TestHostReaderIdle(t *testing.T) {
	_, b := tcpPair(t)
	r := newHostReader(b)
	defer r.close()
	if r.raw == nil {
		t.Skip("connections keep a buffer of their own here")
	}
	if r.own != nil {
		t.Fatal("a raw reader has a buffer of its own")
	}
}
