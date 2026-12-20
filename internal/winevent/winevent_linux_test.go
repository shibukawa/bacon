package winevent

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// decode reads a datagram of the native protocol as journald does.
func decode(t *testing.T, b []byte) map[string]string {
	t.Helper()
	m := map[string]string{}
	for len(b) > 0 {
		nl := bytes.IndexByte(b, '\n')
		if nl < 0 {
			t.Fatalf("unterminated field %q", b)
		}
		line := b[:nl]
		if k, v, ok := bytes.Cut(line, []byte("=")); ok {
			m[string(k)] = string(v)
			b = b[nl+1:]
			continue
		}
		b = b[nl+1:]
		if len(b) < 8 {
			t.Fatalf("field %s: no length", line)
		}
		n := binary.LittleEndian.Uint64(b)
		b = b[8:]
		if uint64(len(b)) < n+1 || b[n] != '\n' {
			t.Fatalf("field %s: bad length %d", line, n)
		}
		m[string(line)] = string(b[:n])
		b = b[n+1:]
	}
	return m
}

func TestEncode(t *testing.T) {
	fields := []field{{"MESSAGE", "plain"}, {"EMPTY", ""}, {"MULTI", "two\nlines\n"}, {"EQ", "a=b"}}
	b := encode(fields)
	want := "MESSAGE=plain\nEMPTY=\nMULTI\n\x0a\x00\x00\x00\x00\x00\x00\x00two\nlines\n\nEQ=a=b\n"
	if string(b) != want {
		t.Fatalf("encode = %q, want %q", b, want)
	}
	m := decode(t, b)
	for _, f := range fields {
		if m[f.key] != f.value {
			t.Errorf("%s = %q, want %q", f.key, m[f.key], f.value)
		}
	}
}

// listen makes a journal socket in a temporary directory and has dial use it.
func listen(t *testing.T) int {
	t.Helper()
	path := filepath.Join(t.TempDir(), "socket")
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	if err := unix.Bind(fd, &unix.SockaddrUnix{Name: path}); err != nil {
		t.Fatal(err)
	}
	unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 5})
	old := socketPath
	socketPath = path
	t.Cleanup(func() { socketPath = old })
	return fd
}

func receive(t *testing.T, fd int) map[string]string {
	t.Helper()
	buf := make([]byte, 1<<16)
	n, err := unix.Read(fd, buf)
	if err != nil {
		t.Fatal(err)
	}
	return decode(t, buf[:n])
}

func TestEvents(t *testing.T) {
	srv := listen(t)
	root := t.TempDir()
	if fd := dial(root); fd >= 0 {
		unix.Close(fd)
		t.Fatal("dial connected without the setting")
	}
	t.Setenv("BACON_HOME", root)
	if err := Install(); err != nil {
		t.Fatal(err)
	}
	fd := dial(root)
	if fd < 0 {
		t.Fatal("dial failed with the setting")
	}
	defer unix.Close(fd)

	c := &Container{Name: "web", ID: "0123456789ab", Image: "alpine"}
	// What ProcessStarted and ProcessExited send, on fd.
	journal.once.Do(func() { journal.fd = fd })
	ProcessStarted(c, 7, 1, 0, "/bin/l\ns")
	m := receive(t, srv)
	for k, v := range map[string]string{
		"MESSAGE": "Container web (alpine) started /bin/l�s.", "PRIORITY": "6", "SYSLOG_IDENTIFIER": "bacon",
		"BACON_EVENT": "start", "MESSAGE_ID": idStarted, "CONTAINER_NAME": "web", "CONTAINER_ID": "0123456789ab",
		"IMAGE_NAME": "alpine", "BACON_PID": "7", "BACON_PARENT_PID": "1", "BACON_UID": "0", "BACON_EXE": "/bin/l�s",
	} {
		if m[k] != v {
			t.Errorf("start: %s = %q, want %q", k, m[k], v)
		}
	}
	ProcessExited(c, 7, "/bin/sh", 3, 0)
	m = receive(t, srv)
	for k, v := range map[string]string{
		"MESSAGE": "/bin/sh of container web (alpine) ended with exit code 3, signal 0.", "BACON_EVENT": "exit",
		"MESSAGE_ID": idExited, "BACON_EXIT_CODE": "3", "BACON_SIGNAL": "0", "BACON_PID": "7",
	} {
		if m[k] != v {
			t.Errorf("exit: %s = %q, want %q", k, m[k], v)
		}
	}
	APIRefused(42, "127.0.0.1:5000", "process 42 runs containers")
	m = receive(t, srv)
	for k, v := range map[string]string{
		"MESSAGE":     "Refused a connection to the Docker Engine API from 127.0.0.1:5000: process 42 runs containers.",
		"PRIORITY":    "4",
		"BACON_EVENT": "refused", "MESSAGE_ID": idRefused, "BACON_PEER_PID": "42", "BACON_PEER_ADDRESS": "127.0.0.1:5000",
	} {
		if m[k] != v {
			t.Errorf("refused: %s = %q, want %q", k, m[k], v)
		}
	}

	if err := Uninstall(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, markerName)); err == nil {
		t.Fatal("Uninstall left the setting")
	}
	if Uninstall() == nil {
		t.Fatal("a second Uninstall succeeded")
	}
}
