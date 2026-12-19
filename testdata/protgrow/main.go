// Command protgrow grows the accessible part of a PROT_NONE mapping page by
// page, as glibc's malloc does with its arenas, and checks that what the
// program stores in a new page before the kernel first looks at it stays.
package main

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

func main() {
	const page = 4096
	const pages = 64
	mem, err := syscall.Mmap(-1, 0, pages*page, syscall.PROT_NONE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		fail("mmap: %v", err)
	}
	var p [2]int
	if err := syscall.Pipe(p[:]); err != nil {
		fail("pipe: %v", err)
	}
	for i := range pages {
		pg := mem[i*page : (i+1)*page]
		if _, _, e := syscall.Syscall(syscall.SYS_MPROTECT, uintptr(unsafe.Pointer(&pg[0])), page, syscall.PROT_READ|syscall.PROT_WRITE); e != 0 {
			fail("mprotect: %v", e)
		}
		pg[0] = byte(i + 1) // the program's store first
		if _, err := syscall.Write(p[1], []byte{0xAA}); err != nil {
			fail("write: %v", err)
		}
		if _, err := syscall.Read(p[0], pg[100:101]); err != nil { // then the kernel's
			fail("read: %v", err)
		}
		if pg[0] != byte(i+1) || pg[100] != 0xAA {
			fail("page %d: %#x %#x, want %#x 0xaa", i, pg[0], pg[100], i+1)
		}
	}
	fmt.Println("ok")
}

func fail(format string, args ...any) {
	fmt.Printf(format+"\n", args...)
	os.Exit(1)
}
