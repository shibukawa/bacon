package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// sysctl is called by its path: /usr/sbin is not on every PATH.
func sysctl(name string) string {
	b, _ := exec.Command("/usr/sbin/sysctl", "-n", name).Output()
	return strings.TrimSpace(string(b))
}

var (
	physFootprint = regexp.MustCompile(`phys_footprint:\s+(\d+) B`)
	procs         = flag.String("procs", `(^|/)bacon$|/\.bacon/|/bacon/bin/|/Docker\.app/|com\.docker\.|^/usr/local/bin/container-|^/usr/local/libexec/container/|Virtualization\.VirtualMachine$`,
		"on macOS, the memory test counts the processes of this user whose executable matches this (empty: all of them)")
)

// memoryInUse is what the processes of the engine take, as footprint counts
// it: their own pages, compressed ones included. What vm_stat reports as free
// or inactive does not do: macOS compresses the pages of other programs to make
// room, the more so when memory is short, and gives the file cache back and
// forth, so ten containers came out as taking nothing. The engines run as this
// user, and -procs picks their processes out: bacon serve with the processes
// of its containers, Docker Desktop with its virtual machine, Apple's
// container with its API server, its plugins and the virtual machines. Counting every
// process of the user instead (an empty -procs) takes in what the browser and the
// rest do meanwhile, a hundred MB either way.
func memoryInUse() uint64 {
	b, err := exec.Command("/bin/ps", "-U", strconv.Itoa(os.Getuid()), "-o", "pid=,comm=").Output()
	if err != nil {
		return 0
	}
	match, err := regexp.Compile(*procs)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bench: -procs:", err)
		os.Exit(2)
	}
	pids := make(chan string)
	var mu sync.Mutex
	var used uint64
	var again []string
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for pid := range pids {
				v, ok := footprint(pid)
				mu.Lock()
				used += v
				if !ok {
					again = append(again, pid)
				}
				mu.Unlock()
			}
		})
	}
	for _, l := range strings.Split(string(b), "\n") {
		pid, comm, _ := strings.Cut(strings.TrimSpace(l), " ")
		if pid != "" && match.MatchString(strings.TrimSpace(comm)) {
			pids <- pid
		}
	}
	close(pids)
	wg.Wait()
	// footprint sometimes fails to find a process while others run; one at a
	// time it finds them, but for those that are gone or not ours to inspect.
	for _, pid := range again {
		v, _ := footprint(pid)
		used += v
	}
	return used
}

// footprint gives the phys_footprint of a process.
func footprint(pid string) (uint64, bool) {
	out, err := exec.Command("/usr/bin/footprint", "--noCategories", "-f", "bytes", pid).Output()
	if err != nil {
		return 0, false
	}
	m := physFootprint.FindSubmatch(out)
	if m == nil {
		return 0, false
	}
	v, _ := strconv.ParseUint(string(m[1]), 10, 64)
	return v, true
}

func totalMemory() uint64 {
	n, _ := strconv.ParseUint(sysctl("hw.memsize"), 10, 64)
	return n
}

func cpuName() string {
	if s := sysctl("machdep.cpu.brand_string"); s != "" {
		return s
	}
	return cpuFallback()
}
