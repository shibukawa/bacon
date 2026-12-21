// Command affinity checks sched_setaffinity and sched_getaffinity in a
// container whose cpuset is CPUs 0-1: a thread's mask is what it set,
// intersected with the cpuset; one without a CPU of the cpuset is EINVAL;
// another thread and a child (forked and executed) inherit it; and
// /proc/self/task/TID/status shows it; /sys/devices/system/cpu lists all the
// CPUs all the same. It prints "ok" or what went wrong.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

func fail(format string, a ...any) {
	fmt.Printf(format+"\n", a...)
	os.Exit(1)
}

func get(tid int) uint64 {
	var m [16]uint64
	n, _, e := syscall.RawSyscall(syscall.SYS_SCHED_GETAFFINITY, uintptr(tid), 128, uintptr(unsafe.Pointer(&m)))
	if e != 0 {
		fail("sched_getaffinity(%d): %v", tid, e)
	}
	if n == 0 || n%8 != 0 {
		fail("sched_getaffinity returned %d", n)
	}
	return m[0]
}

func set(tid int, m uint64) syscall.Errno {
	_, _, e := syscall.RawSyscall(syscall.SYS_SCHED_SETAFFINITY, uintptr(tid), 8, uintptr(unsafe.Pointer(&m)))
	return e
}

func main() {
	runtime.LockOSThread()
	if len(os.Args) > 1 { // the child
		if m := get(0); m != 2 {
			fail("the child has %#x", m)
		}
		fmt.Println("ok")
		return
	}
	if m := get(0); m != 3 {
		fail("start: %#x", m)
	}
	// /sys lists every CPU of /proc/cpuinfo, whatever the cpuset.
	info, _ := os.ReadFile("/proc/cpuinfo")
	n := strings.Count(string(info), "processor\t")
	want := fmt.Sprintf("0-%d\n", n-1)
	for _, f := range []string{"possible", "present", "online"} {
		if b, err := os.ReadFile("/sys/devices/system/cpu/" + f); err != nil || string(b) != want {
			fail("/sys/devices/system/cpu/%s: %q %v, want %q", f, b, err, want)
		}
	}
	for i := range n {
		if st, err := os.Stat(fmt.Sprintf("/sys/devices/system/cpu/cpu%d", i)); err != nil || !st.IsDir() {
			fail("/sys/devices/system/cpu/cpu%d: %v", i, err)
		}
	}
	if e := set(0, 1<<2); e != syscall.EINVAL {
		fail("a CPU outside the cpuset: %v", e)
	}
	if e := set(0, 0); e != syscall.EINVAL {
		fail("no CPU: %v", e)
	}
	if _, _, e := syscall.RawSyscall(syscall.SYS_SCHED_GETAFFINITY, 0, 0, 0); e != syscall.EINVAL {
		fail("size 0: %v", e)
	}
	if e := set(1<<22, 1); e != syscall.ESRCH {
		fail("no such thread: %v", e)
	}
	if e := set(0, 1<<1|1<<2); e != 0 {
		fail("sched_setaffinity: %v", e)
	}
	if m := get(0); m != 2 {
		fail("after setting CPUs 1-2: %#x", m)
	}
	tid := unix.Gettid()
	st, _ := os.ReadFile(fmt.Sprintf("/proc/self/task/%d/status", tid))
	if !strings.Contains(string(st), "Cpus_allowed_list:\t1\n") {
		fail("status: %s", st)
	}
	// A new thread, from this one.
	done := make(chan uint64)
	go func() {
		runtime.LockOSThread()
		done <- get(0)
	}()
	// Go makes threads from a thread of its own (templateThread) once one
	// is locked, which has the mask the program started with: either is
	// fine, as long as it is a mask of the cpuset.
	if m := <-done; m != 2 && m != 3 {
		fail("a new thread has %#x", m)
	}
	cmd := exec.Command("/proc/self/exe", "child")
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "ok\n" {
		fail("child: %v %q", err, out)
	}
	// By its ID.
	if e := set(tid, 1); e != 0 {
		fail("sched_setaffinity(%d): %v", tid, e)
	}
	if m := get(tid); m != 1 {
		fail("sched_getaffinity(%d): %#x", tid, m)
	}
	fmt.Println("ok")
}
