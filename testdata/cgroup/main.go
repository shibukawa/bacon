// Command cgroup checks the container's cgroup v2 view: the files that
// runtimes size themselves by, GOMAXPROCS from cpu.max and the cpuset.
// WANT_MEM, WANT_CPU_MAX, WANT_PROCS and WANT_AFFINITY say what to expect.
// It prints "ok" or what went wrong.
package main

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func fail(format string, a ...any) {
	fmt.Printf(format+"\n", a...)
	os.Exit(1)
}

func read(name string) string {
	b, err := os.ReadFile("/sys/fs/cgroup/" + name)
	if err != nil {
		fail("%v", err)
	}
	return strings.TrimSpace(string(b))
}

func main() {
	if got, want := read("memory.max"), os.Getenv("WANT_MEM"); got != want {
		fail("memory.max is %q, want %q", got, want)
	}
	if got, want := read("cpu.max"), os.Getenv("WANT_CPU_MAX"); got != want {
		fail("cpu.max is %q, want %q", got, want)
	}
	if got, want := strconv.Itoa(runtime.GOMAXPROCS(0)), os.Getenv("WANT_PROCS"); got != want {
		fail("GOMAXPROCS is %s, want %s", got, want)
	}
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		fail("sched_getaffinity: %v", err)
	}
	if got, want := strconv.Itoa(set.Count()), os.Getenv("WANT_AFFINITY"); got != want {
		fail("sched_getaffinity has %s CPUs, want %s", got, want)
	}
	for _, f := range []string{"cgroup.controllers", "memory.current", "memory.peak", "memory.stat", "cpu.stat", "pids.current", "cgroup.procs"} {
		if read(f) == "" {
			fail("%s is empty", f)
		}
	}
	if !strings.Contains(read("cgroup.controllers"), "memory") {
		fail("no memory controller: %q", read("cgroup.controllers"))
	}
	if !strings.Contains(read("cgroup.procs"), strconv.Itoa(os.Getpid())) {
		fail("cgroup.procs %q does not have %d", read("cgroup.procs"), os.Getpid())
	}
	var st unix.Statfs_t
	if err := unix.Statfs("/sys/fs/cgroup", &st); err != nil || st.Type != unix.CGROUP2_SUPER_MAGIC {
		fail("statfs /sys/fs/cgroup: type %#x, %v", st.Type, err)
	}
	mi, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil || !strings.Contains(string(mi), " /sys/fs/cgroup ") || !strings.Contains(string(mi), " - cgroup2 ") {
		fail("mountinfo has no cgroup2 at /sys/fs/cgroup: %q, %v", mi, err)
	}
	cg, _ := os.ReadFile("/proc/self/cgroup")
	if string(cg) != "0::/\n" {
		fail("/proc/self/cgroup is %q", cg)
	}
	fmt.Println("ok")
}
