// Command tlbstale looks for mappings that outlive munmap: threads write a
// region, it is unmapped and mapped again at the same address, and the
// threads read it, which must give zeros. A thread whose vCPU kept an old
// translation reads what the region had, or what its pages hold since.
//
// Between munmap and mmap another thread of the Go runtime may map the
// freed address for itself. Then the region moves to wherever the kernel
// puts it and the rounds go on there.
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
	// region is mapped again at the same place below, or moved when the
	// runtime took the place. The workers read it after each start, which
	// orders it after the write.
	region := m
	addr := uintptr(unsafe.Pointer(&m[0]))
	moved := 0
	start := make([]chan int, workers)
	var done sync.WaitGroup
	bad := 0
	var mu sync.Mutex
	for w := range workers {
		start[w] = make(chan int)
		go func() {
			runtime.LockOSThread()
			for r := range start[w] {
				part := region[w*size/workers : (w+1)*size/workers]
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
		if e == unix.EEXIST {
			// The runtime mapped part of the place since munmap. Leave
			// that to it and go on with a region elsewhere.
			m, err := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
			if err != nil {
				panic(fmt.Sprint("mmap elsewhere: ", err))
			}
			region = m
			addr = uintptr(unsafe.Pointer(&m[0]))
			moved++
		} else if e != 0 || got != addr {
			panic(fmt.Sprint("mmap again: ", e))
		}
		step(0)
	}
	fmt.Printf("%d stale pages in %d rounds, %d moved\n", bad, rounds, moved)
	if bad > 0 {
		os.Exit(1)
	}
}
