package main

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func init() { checks["manyprocs"] = checkManyProcs }

// checkManyProcs has 300 processes at once, each with an address space of
// its own: more than the 255 ASIDs of arm64.
func checkManyProcs() {
	const n = 300
	var pids []int
	for range n {
		// The child only waits for its signal, with raw system calls (a
		// fork: arm64 has neither fork nor pause).
		pid, _, e := syscall.RawSyscall6(unix.SYS_CLONE, uintptr(unix.SIGCHLD), 0, 0, 0, 0, 0)
		if e != 0 {
			check(false, "fork %d: %v", len(pids), e)
			break
		}
		if pid == 0 {
			for {
				syscall.RawSyscall6(unix.SYS_PPOLL, 0, 0, 0, 0, 0, 0)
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
