package wire

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"golang.org/x/sys/unix"
)

func pair(t *testing.T, max uint32) (a, b *Conn) {
	t.Helper()
	p, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	return New(p[0], max), New(p[1], max)
}

func TestMessages(t *testing.T) {
	a, b := pair(t, 8<<20)
	defer b.Close()
	var pp [2]int
	if err := unix.Pipe2(pp[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer unix.Close(pp[0])
	big := bytes.Repeat([]byte("0123456789abcdef"), 5<<20/16) // more than the socket holds
	sent := []*Msg{
		{Op: OpSubmit, Seq: 7, Err: -22, A: [6]uint64{1, 2, 3, 4, 5, 1 << 63}, Data: big, FD: NoFD},
		{Op: OpExport, Seq: 8, FD: pp[1]},
		{Op: OpFenceDone, Data: []byte("x"), FD: pp[1]},
		{Op: OpUnref, FD: NoFD},
	}
	go func() {
		for _, m := range sent {
			if err := a.Send(m); err != nil {
				t.Error(err)
			}
		}
		a.Close()
	}()
	for _, want := range sent {
		m, err := b.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if m.Op != want.Op || m.Seq != want.Seq || m.Err != want.Err || m.A != want.A || !bytes.Equal(m.Data, want.Data) {
			t.Errorf("op %d: got another message", want.Op)
		}
		if (m.FD == NoFD) != (want.FD == NoFD) {
			t.Errorf("op %d: descriptor %d", want.Op, m.FD)
		}
		if m.FD != NoFD {
			if _, err := unix.Write(m.FD, []byte("y")); err != nil {
				t.Error(err)
			}
			unix.Close(m.FD)
		}
	}
	if _, err := b.Recv(); err != io.EOF {
		t.Errorf("at the end: %v", err)
	}
}

// A message that says it is longer than allowed, and one cut short.
func TestBadMessages(t *testing.T) {
	a, b := pair(t, 100)
	var h [headerSize]byte
	binary.LittleEndian.PutUint32(h[12:], 101)
	unix.Write(a.fd, h[:])
	if _, err := b.Recv(); err == nil {
		t.Error("too long a message was taken")
	}
	a.Close()
	b.Close()
	a, b = pair(t, 100)
	defer b.Close()
	unix.Write(a.fd, h[:20])
	a.Close()
	if _, err := b.Recv(); err != io.ErrUnexpectedEOF {
		t.Errorf("cut short: %v", err)
	}
}
