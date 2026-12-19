// Command falloc checks the modes of fallocate: punching holes, zeroing,
// collapsing and inserting ranges, and the errors Linux gives. It prints
// "ok" or what went wrong.
package main

import (
	"bytes"
	"fmt"
	"os"
	"syscall"
)

const (
	keepSize = 0x01
	punch    = 0x02
	collapse = 0x08
	zero     = 0x10
	insert   = 0x20

	block = 4096
)

func main() {
	f, err := os.OpenFile("/tmp/falloc", os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		fail("open: %v", err)
	}
	fd := int(f.Fd())
	// Four blocks: each filled with its number, 1 to 4.
	reset := func() {
		must(f.Truncate(0), "truncate")
		for i := 1; i <= 4; i++ {
			if _, err := f.WriteAt(bytes.Repeat([]byte{byte(i)}, block), int64(i-1)*block); err != nil {
				fail("write: %v", err)
			}
		}
	}

	// A hole reads as zeros, the size stays, and a shared mapping sees it.
	reset()
	m, err := syscall.Mmap(fd, 0, 4*block, syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		fail("mmap: %v", err)
	}
	must(syscall.Fallocate(fd, punch|keepSize, block+100, 200), "punch")
	expect(f, 4*block, map[int64]byte{block + 99: 2, block + 100: 0, block + 299: 0, block + 300: 2})
	if m[block+100] != 0 || m[block+300] != 2 {
		fail("the mapping sees %d and %d around the hole", m[block+100], m[block+300])
	}
	syscall.Munmap(m)
	// Past the end it does not extend the file.
	must(syscall.Fallocate(fd, punch|keepSize, 3*block, 10*block), "punch past the end")
	expect(f, 4*block, map[int64]byte{3*block - 1: 3, 3 * block: 0, 4*block - 1: 0})

	// Zeroing a range keeps the size with KEEP_SIZE, and else extends it.
	reset()
	must(syscall.Fallocate(fd, zero|keepSize, 3*block+10, 2*block), "zero, keep size")
	expect(f, 4*block, map[int64]byte{3*block + 9: 4, 3*block + 10: 0})
	must(syscall.Fallocate(fd, zero, 3*block, 2*block), "zero")
	expect(f, 5*block, map[int64]byte{3*block - 1: 3, 3 * block: 0, 5*block - 1: 0})

	// Collapsing a block moves the rest down.
	reset()
	must(syscall.Fallocate(fd, collapse, block, block), "collapse")
	expect(f, 3*block, map[int64]byte{0: 1, block: 3, 2 * block: 4, 3*block - 1: 4})

	// Inserting a block moves the rest up and leaves zeros.
	reset()
	must(syscall.Fallocate(fd, insert, block, block), "insert")
	expect(f, 5*block, map[int64]byte{block - 1: 1, block: 0, 2*block - 1: 0, 2 * block: 2, 4 * block: 4, 5*block - 1: 4})

	// Plain allocation extends, unless KEEP_SIZE.
	reset()
	must(syscall.Fallocate(fd, 0, 0, 6*block), "allocate")
	expect(f, 6*block, map[int64]byte{4*block - 1: 4, 4 * block: 0})
	must(syscall.Fallocate(fd, keepSize, 0, 9*block), "allocate, keep size")
	expect(f, 6*block, nil)

	for _, tc := range []struct {
		what      string
		mode      uint32
		off, n    int64
		want      syscall.Errno
		otherFile *os.File
	}{
		{"punch without KEEP_SIZE", punch, 0, 1, syscall.EOPNOTSUPP, nil},
		{"punch and zero", punch | zero | keepSize, 0, 1, syscall.EOPNOTSUPP, nil},
		{"collapse with KEEP_SIZE", collapse | keepSize, 0, block, syscall.EINVAL, nil},
		{"collapse, unaligned", collapse, 100, block, syscall.EINVAL, nil},
		{"collapse to the end", collapse, 5 * block, block, syscall.EINVAL, nil},
		{"insert past the end", insert, 6 * block, block, syscall.EINVAL, nil},
		{"length 0", 0, 0, 0, syscall.EINVAL, nil},
		{"negative offset", 0, -1, 1, syscall.EINVAL, nil},
		{"unknown mode", 0x80, 0, 1, syscall.EOPNOTSUPP, nil},
		{"read-only file", 0, 0, 1, syscall.EBADF, readOnly()},
	} {
		on := fd
		if tc.otherFile != nil {
			on = int(tc.otherFile.Fd())
		}
		if err := syscall.Fallocate(on, tc.mode, tc.off, tc.n); err != tc.want {
			fail("%s: %v, want %v", tc.what, err, tc.want)
		}
	}
	fmt.Println("ok")
}

func readOnly() *os.File {
	f, err := os.Open("/tmp/falloc")
	if err != nil {
		fail("open: %v", err)
	}
	return f
}

// expect checks the size of f and the bytes at some offsets.
func expect(f *os.File, size int64, at map[int64]byte) {
	st, err := f.Stat()
	if err != nil || st.Size() != size {
		fail("size %d (%v), want %d", st.Size(), err, size)
	}
	b := make([]byte, size)
	if _, err := f.ReadAt(b, 0); err != nil {
		fail("read: %v", err)
	}
	for off, v := range at {
		if b[off] != v {
			fail("byte %d is %d, want %d", off, b[off], v)
		}
	}
}

func must(err error, what string) {
	if err != nil {
		fail("%s: %v", what, err)
	}
}

func fail(format string, args ...any) {
	fmt.Printf(format+"\n", args...)
	os.Exit(1)
}
