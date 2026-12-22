package main

import (
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func init() { checks["tagged"] = checkTagged }

// tag puts a tag in the top byte of an address, as bionic's allocator does
// with the pointers it returns.
func tag(va uintptr) uintptr { return va | 0x5a<<56 }

// checkTagged uses addresses with a tag in their top byte, which the MMU
// ignores for user addresses on arm64 (TBI): in loads and stores, and in
// system calls once the program enables them (PR_SET_TAGGED_ADDR_CTRL).
// The memory is not Go's, so the collector does not mind the tags.
func checkTagged() {
	const PR_SET_TAGGED_ADDR_CTRL, PR_GET_TAGGED_ADDR_CTRL, PR_TAGGED_ADDR_ENABLE = 55, 56, 1
	r, _, e := unix.Syscall6(unix.SYS_PRCTL, PR_SET_TAGGED_ADDR_CTRL, PR_TAGGED_ADDR_ENABLE, 0, 0, 0, 0)
	check(e == 0 && r == 0, "PR_SET_TAGGED_ADDR_CTRL: %d %v", r, e)
	r, _, e = unix.Syscall6(unix.SYS_PRCTL, PR_GET_TAGGED_ADDR_CTRL, 0, 0, 0, 0, 0)
	check(e == 0 && r&PR_TAGGED_ADDR_ENABLE != 0, "PR_GET_TAGGED_ADDR_CTRL: %d %v", r, e)
	_, _, e = unix.Syscall6(unix.SYS_PRCTL, PR_SET_TAGGED_ADDR_CTRL, 1<<1, 0, 0, 0, 0) // MTE
	check(e == unix.EINVAL, "PR_SET_TAGGED_ADDR_CTRL with MTE: %v", e)

	m, err := unix.Mmap(-1, 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	must(err)
	defer unix.Munmap(m)
	page := uintptr(unsafe.Pointer(&m[0]))

	// The first store faults the page in through the tagged address.
	*(*byte)(unsafe.Pointer(tag(page) + 100)) = 0x42
	check(m[100] == 0x42, "store through a tagged pointer: %#x", m[100])
	m[101] = 0x43
	check(*(*byte)(unsafe.Pointer(tag(page) + 101)) == 0x43, "load through a tagged pointer")

	// System calls read and write through tagged buffers.
	var p [2]int
	must(unix.Pipe(p[:]))
	defer unix.Close(p[0])
	defer unix.Close(p[1])
	copy(m, "tagged")
	n, _, e := unix.Syscall(unix.SYS_WRITE, uintptr(p[1]), tag(page), 6)
	check(e == 0 && n == 6, "write from a tagged buffer: %d %v", n, e)
	n, _, e = unix.Syscall(unix.SYS_READ, uintptr(p[0]), tag(page)+1000, 6)
	check(e == 0 && n == 6 && string(m[1000:1006]) == "tagged", "read into a tagged buffer: %d %v %q", n, e, m[1000:1006])

	// A futex is the same with and without its tag.
	const FUTEX_WAIT, FUTEX_WAKE, FUTEX_PRIVATE_FLAG = 0, 1, 128
	word := page + 2048
	woken := make(chan uintptr, 1)
	go func() {
		ts := unix.Timespec{Sec: 5}
		_, _, e := unix.Syscall6(unix.SYS_FUTEX, word, FUTEX_WAIT|FUTEX_PRIVATE_FLAG, 0, uintptr(unsafe.Pointer(&ts)), 0, 0)
		woken <- uintptr(e)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		n, _, _ = unix.Syscall6(unix.SYS_FUTEX, tag(word), FUTEX_WAKE|FUTEX_PRIVATE_FLAG, 1, 0, 0, 0)
		if n == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	check(n == 1, "FUTEX_WAKE at the tagged address woke %d", n)
	check(<-woken == 0, "FUTEX_WAIT at the untagged address did not end by a wakeup")
}
