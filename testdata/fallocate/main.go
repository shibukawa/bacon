// Command fallocate checks the modes of fallocate(2): punching holes and
// zeroing ranges change the data (also as a shared mapping sees it) and the
// size as on Linux, and bad combinations fail. It prints "ok" or what went
// wrong.
package main

import (
	"bytes"
	"fmt"
	"os"
	"syscall"
)

const (
	keepSize  = 0x01
	punchHole = 0x02
	noHide    = 0x04
	collapse  = 0x08
	zeroRange = 0x10
	insert    = 0x20
)

func main() {
	path := "/tmp/falloc"
	if len(os.Args) > 1 {
		path = os.Args[1]
	}
	data := bytes.Repeat([]byte{0xff}, 64<<10)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		fail("write: %v", err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		fail("open: %v", err)
	}
	fd := int(f.Fd())
	m, err := syscall.Mmap(fd, 0, len(data), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		fail("mmap: %v", err)
	}
	m[50000] = 0xee // written through the mapping only: must survive

	for _, c := range []struct {
		mode       uint32
		off, n     int64
		want       error
		wantDetail string
	}{
		{punchHole, 0, 10, syscall.EOPNOTSUPP, "punch without keep size"},
		{punchHole | zeroRange | keepSize, 0, 10, syscall.EINVAL, "punch and zero"},
		{collapse, 0, 4096, syscall.EOPNOTSUPP, "collapse"},
		{insert, 0, 4096, syscall.EOPNOTSUPP, "insert"},
		{collapse | keepSize, 0, 4096, syscall.EINVAL, "collapse with keep size"},
		{noHide | punchHole | keepSize, 0, 10, syscall.EOPNOTSUPP, "no hide stale"},
		{keepSize, 0, 0, syscall.EINVAL, "zero length"},
		{keepSize, -1, 10, syscall.EINVAL, "negative offset"},
	} {
		if err := syscall.Fallocate(fd, c.mode, c.off, c.n); err != c.want {
			fail("%s: %v, want %v", c.wantDetail, err, c.want)
		}
	}
	ro, _ := os.Open(path)
	if err := syscall.Fallocate(int(ro.Fd()), punchHole|keepSize, 0, 10); err != syscall.EBADF {
		fail("read-only file: %v", err)
	}
	ro.Close()
	var p [2]int
	syscall.Pipe(p[:])
	if err := syscall.Fallocate(p[1], 0, 0, 10); err != syscall.ESPIPE {
		fail("pipe: %v", err)
	}

	// A hole, unaligned at both ends.
	if err := syscall.Fallocate(fd, punchHole|keepSize, 1000, 9000); err != nil {
		fail("punch: %v", err)
	}
	clear(data[1000:10000])
	// Past the end: the size stays.
	if err := syscall.Fallocate(fd, punchHole|keepSize, 60000, 100000); err != nil {
		fail("punch past the end: %v", err)
	}
	clear(data[60000:])
	// Zeroing a range, aligned.
	if err := syscall.Fallocate(fd, zeroRange, 16384, 8192); err != nil {
		fail("zero range: %v", err)
	}
	clear(data[16384:24576])
	data[50000] = 0xee
	check(f, m, data, "after punching and zeroing")

	// Zeroing past the end grows the file, unless KEEP_SIZE.
	if err := syscall.Fallocate(fd, zeroRange|keepSize, 65536, 4096); err != nil {
		fail("zero range, keep size: %v", err)
	}
	check(f, m, data, "after zeroing past the end with keep size")
	if err := syscall.Fallocate(fd, zeroRange, 65000, 5000); err != nil {
		fail("zero range past the end: %v", err)
	}
	clear(data[65000:])
	data = append(data, make([]byte, 70000-len(data))...)
	check(f, m, data, "after zeroing past the end")
	// Plain allocation grows the file too, but not with KEEP_SIZE.
	if err := syscall.Fallocate(fd, keepSize, 0, 100000); err != nil {
		fail("allocate keep size: %v", err)
	}
	if err := syscall.Fallocate(fd, 0, 0, 80000); err != nil {
		fail("allocate: %v", err)
	}
	data = append(data, make([]byte, 10000)...)
	check(f, m, data, "after allocating")
	fmt.Println("ok")
}

func check(f *os.File, m, want []byte, when string) {
	fi, err := f.Stat()
	if err != nil {
		fail("stat: %v", err)
	}
	if fi.Size() != int64(len(want)) {
		fail("%s: size %d, want %d", when, fi.Size(), len(want))
	}
	got := make([]byte, len(want))
	if _, err := f.ReadAt(got, 0); err != nil {
		fail("%s: read: %v", when, err)
	}
	if i := diff(got, want); i >= 0 {
		fail("%s: byte %d read %#x, want %#x", when, i, got[i], want[i])
	}
	if i := diff(m, want[:len(m)]); i >= 0 {
		fail("%s: byte %d of the mapping %#x, want %#x", when, i, m[i], want[i])
	}
}

func diff(a, b []byte) int {
	for i := range a {
		if a[i] != b[i] {
			return i
		}
	}
	return -1
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
