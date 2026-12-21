package main

import (
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

func init() { checks["manyprocs"] = checkManyProcs }

// checkManyProcs has 300 processes at once, each with an address space of
// its own: more than there are ASIDs on arm64, where the TLB is tagged with
// them, so it is for x86-64 only.
func checkManyProcs() {
	if runtime.GOARCH != "amd64" {
		return
	}
	const n = 300
	var pids []int
	for range n {
		// The child only waits for its signal, with raw system calls.
		pid, _, e := syscall.RawSyscall(syscall.SYS_FORK, 0, 0, 0)
		if e != 0 {
			check(false, "fork %d: %v", len(pids), e)
			break
		}
		if pid == 0 {
			for {
				syscall.RawSyscall(syscall.SYS_PAUSE, 0, 0, 0)
			}
		}
		pids = append(pids, int(pid))
	}
	check(len(pids) == n, "%d processes of %d", len(pids), n)
	for _, pid := range pids {
		unix.Kill(pid, unix.SIGKILL)
	}
	for _, pid := range pids {
		var ws unix.WaitStatus
		unix.Wait4(pid, &ws, 0, nil)
	}
}
