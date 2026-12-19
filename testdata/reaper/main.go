// Command reaper checks PR_SET_CHILD_SUBREAPER and PR_SET_PDEATHSIG: the
// grandchildren of a subreaper become its children when their parent ends,
// and one that asked for a signal on its parent's death gets it then. It
// prints "ok" or what went wrong.
package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
	"unsafe"
)

const (
	prSetPdeathsig      = 1
	prGetPdeathsig      = 2
	prSetChildSubreaper = 36
	prGetChildSubreaper = 37
)

func prctl(op, arg uintptr) syscall.Errno {
	_, _, e := syscall.RawSyscall(syscall.SYS_PRCTL, op, arg, 0)
	return e
}

func fail(format string, args ...any) {
	fmt.Printf(format+"\n", args...)
	os.Exit(1)
}

func main() {
	if len(os.Args) == 1 {
		// This is init, which orphans go to anyway: the subreaper is a
		// child of it.
		cmd := exec.Command("/proc/self/exe", "subreaper")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			fail("subreaper: %v", err)
		}
		return
	}
	if os.Args[1] != "subreaper" {
		switch os.Args[1] {
		case "middle":
			middle()
		case "short":
			time.Sleep(300 * time.Millisecond)
		case "long":
			var sig int32
			prctl(prGetPdeathsig, uintptr(unsafe.Pointer(&sig)))
			if sig != int32(syscall.SIGTERM) {
				fmt.Fprintf(os.Stderr, "PR_GET_PDEATHSIG says %d\n", sig)
				os.Exit(2)
			}
			time.Sleep(30 * time.Second)
		}
		return
	}
	if e := prctl(prSetChildSubreaper, 1); e != 0 {
		fail("PR_SET_CHILD_SUBREAPER: %v", e)
	}
	var on int32
	if prctl(prGetChildSubreaper, uintptr(unsafe.Pointer(&on))); on != 1 {
		fail("PR_GET_CHILD_SUBREAPER says %d", on)
	}
	cmd := exec.Command("/proc/self/exe", "middle")
	cmd.Stderr = os.Stderr
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		fail("start: %v", err)
	}
	s := bufio.NewScanner(out)
	var pids [2]int
	for i := range pids {
		if !s.Scan() {
			fail("no pid from the middle process")
		}
		pids[i], _ = strconv.Atoi(s.Text())
	}
	if err := cmd.Wait(); err != nil {
		fail("middle: %v", err)
	}
	// Both grandchildren are ours now: wait for them.
	start := time.Now()
	got := map[int]syscall.WaitStatus{}
	for len(got) < 2 {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, 0, nil)
		if err != nil {
			fail("wait4 after %d of the grandchildren: %v", len(got), err)
		}
		got[pid] = ws
	}
	if ws, ok := got[pids[0]]; !ok || !ws.Exited() || ws.ExitStatus() != 0 {
		fail("the short one (%d): %v %v", pids[0], ok, ws)
	}
	if ws, ok := got[pids[1]]; !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
		fail("the long one (%d): %v %v", pids[1], ok, ws)
	}
	if d := time.Since(start); d > 5*time.Second {
		fail("the grandchildren ended after %v", d)
	}
	fmt.Println("ok")
}

// middle starts the grandchildren and ends without waiting for them.
func middle() {
	short := exec.Command("/proc/self/exe", "short")
	long := exec.Command("/proc/self/exe", "long")
	long.Stderr = os.Stderr
	long.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	for _, c := range []*exec.Cmd{short, long} {
		if err := c.Start(); err != nil {
			fail("start: %v", err)
		}
		fmt.Println(c.Process.Pid)
	}
	time.Sleep(100 * time.Millisecond) // the long one has set its signal
}
