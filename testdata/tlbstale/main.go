// Command tlbstale looks for mappings that outlive munmap: threads write a
// region, it is unmapped and mapped again at the same address, and the
// threads read it, which must give zeros. A thread whose vCPU kept an old
// translation reads what the region had, or what its pages hold since.
package main

import (
	"fmt"
	"os"
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	size    = 1 << 20
	workers = 8
	rounds  = 3000
)

func main() {
	runtime.GOMAXPROCS(workers + 1)
	m, err := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		panic(err)
	}
	region := m // mapped again at the same place below
	addr := uintptr(unsafe.Pointer(&m[0]))
	start := make([]chan int, workers)
	var done sync.WaitGroup
	bad := 0
	var mu sync.Mutex
	for w := range workers {
		start[w] = make(chan int)
		go func() {
			runtime.LockOSThread()
			part := region[w*size/workers : (w+1)*size/workers]
			for r := range start[w] {
				if r > 0 { // write
					for i := 0; i < len(part); i += 4096 {
						part[i] = byte(r)
					}
				} else { // read: must be zeros
					for i := 0; i < len(part); i += 4096 {
						if v := part[i]; v != 0 {
							mu.Lock()
							if bad < 5 {
								fmt.Printf("stale: worker %d page %d reads %d\n", w, (w*size/workers+i)/4096, v)
							}
							bad++
							mu.Unlock()
						}
					}
				}
				done.Done()
			}
		}()
	}
	step := func(r int) {
		done.Add(workers)
		for w := range workers {
			start[w] <- r
		}
		done.Wait()
	}
	for r := 1; r <= rounds; r++ {
		step(r%250 + 1)
		if _, _, e := unix.Syscall(unix.SYS_MUNMAP, addr, size, 0); e != 0 {
			panic(e)
		}
		got, _, e := unix.Syscall6(unix.SYS_MMAP, addr, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON|unix.MAP_FIXED_NOREPLACE, ^uintptr(0), 0)
		if e != 0 || got != addr {
			panic(fmt.Sprint("mmap again: ", e))
		}
		step(0)
	}
	fmt.Printf("%d stale pages in %d rounds\n", bad, rounds)
	if bad > 0 {
		os.Exit(1)
	}
}
