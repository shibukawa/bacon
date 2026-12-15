//go:build darwin && arm64

package cfunc

import (
	"bytes"
	"os"
	"syscall"
	"testing"
	"unsafe"
)

func TestCall(t *testing.T) {
	if r, _ := New("", "getpid").Call(); int(int32(r)) != os.Getpid() {
		t.Errorf("getpid: %d, want %d", int32(r), os.Getpid())
	}
	if r, errno := New("", "close").Call(^uintptr(0)); int32(r) != -1 || errno != syscall.EBADF {
		t.Errorf("close(-1): %d, %v", int32(r), errno)
	}
	if _, err := New("", "bacon_no_such_function").Find(); err == nil {
		t.Error("found a function that does not exist")
	}
}

func TestCallVariadic(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	const fGetPath = 50
	buf := make([]byte, 1024)
	if r, errno := New("", "fcntl").CallVariadic(f.Fd(), fGetPath, uintptr(unsafe.Pointer(&buf[0]))); int32(r) != 0 {
		t.Fatalf("fcntl: %v", errno)
	}
	if p, _, _ := bytes.Cut(buf, []byte{0}); string(p) != os.DevNull {
		t.Errorf("path %q, want %q", p, os.DevNull)
	}
}
