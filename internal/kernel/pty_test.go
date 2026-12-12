//go:build windows

package kernel

import (
	"strings"
	"testing"

	. "github.com/shibukawa/tct/internal/linux"
)

// noThread belongs to a process without a controlling terminal.
var noThread = &Thread{P: &Process{}}

func newPty(t *testing.T) (*ptmxFile, *ttyFile, *File) {
	k := &Kernel{}
	k.ptys.init()
	tty := &TTY{k: k, pty: true, tio: defaultTermios()}
	if err := k.ptys.add(tty, 0); err != nil {
		t.Fatal(err)
	}
	tty.slaves = 1
	return &ptmxFile{tty: tty}, &ttyFile{tty: tty}, NewFile(fileBase{}, nil, O_RDWR|O_NONBLOCK, "")
}

// TestPtyEOF checks that ^D ends exactly the read it should end.
func TestPtyEOF(t *testing.T) {
	m, s, f := newPty(t)
	buf := make([]byte, 100)
	for _, c := range []struct {
		in   string
		want []string // "" is end of file
	}{
		{"hello\n\x04", []string{"hello\n", ""}},
		{"abc\x04def\n", []string{"abc", "def\n"}},
		{"\x04\x04x\n", []string{"", "", "x\n"}},
		{"a\nb\n", []string{"a\n", "b\n"}},
	} {
		m.Write(nil, f, []byte(c.in))
		for _, w := range c.want {
			if n, err := s.Read(noThread, f, buf); err != nil || string(buf[:n]) != w {
				t.Errorf("%q: got %q, %v; want %q", c.in, buf[:n], err, w)
			}
		}
		if _, err := s.Read(noThread, f, buf); err != EAGAIN {
			t.Errorf("%q: data left: %v", c.in, err)
		}
	}
}

func TestPtyFlowControl(t *testing.T) {
	m, s, f := newPty(t)
	m.tty.tio.oflag = 0
	n, err := s.Write(noThread, f, []byte(strings.Repeat("x", 3*ptyBuf)))
	if n != ptyBuf || err != nil {
		t.Fatalf("write: %d, %v", n, err)
	}
	if _, err := s.Write(noThread, f, []byte("x")); err != EAGAIN {
		t.Fatalf("write to a full terminal: %v", err)
	}
	if s.Readiness(POLLOUT) != 0 {
		t.Error("full terminal is writable")
	}
	buf := make([]byte, 2*ptyBuf)
	if n, _ := m.Read(nil, f, buf); n != ptyBuf {
		t.Errorf("read %d", n)
	}
	if s.Readiness(POLLOUT) == 0 {
		t.Error("drained terminal is not writable")
	}
}

func TestPtyClose(t *testing.T) {
	m, s, f := newPty(t)
	k := m.tty.k
	buf := make([]byte, 10)
	s.Write(noThread, f, []byte("bye"))
	s.Release()
	if n, err := m.Read(nil, f, buf); string(buf[:n]) != "bye" || err != nil {
		t.Errorf("output before the close: %q, %v", buf[:n], err)
	}
	if _, err := m.Read(nil, f, buf); err != EIO {
		t.Errorf("read after the slave closed: %v", err)
	}
	if m.Readiness(POLLIN) != POLLHUP {
		t.Errorf("readiness %#x", m.Readiness(POLLIN))
	}
	m.Release()
	if k.ptys.dir.Child("0") != nil || k.ptys.get(0) != nil {
		t.Error("terminal still in /dev/pts")
	}
	if k.ptys.dir.Child("ptmx") == nil {
		t.Error("ptmx is gone")
	}
}
