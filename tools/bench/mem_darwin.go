package main

import (
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

func sysctl(name string) string {
	b, _ := exec.Command("sysctl", "-n", name).Output()
	return strings.TrimSpace(string(b))
}

// availableMemory counts the pages that vm_stat reports as free, inactive or
// speculative: what macOS can give to a program without paging.
func availableMemory() uint64 {
	b, err := exec.Command("vm_stat").Output()
	if err != nil {
		return 0
	}
	page := uint64(16384)
	if m := regexp.MustCompile(`page size of (\d+) bytes`).FindSubmatch(b); m != nil {
		page, _ = strconv.ParseUint(string(m[1]), 10, 64)
	}
	var n uint64
	for _, key := range []string{"Pages free", "Pages inactive", "Pages speculative"} {
		if m := regexp.MustCompile(key + `:\s+(\d+)`).FindSubmatch(b); m != nil {
			v, _ := strconv.ParseUint(string(m[1]), 10, 64)
			n += v
		}
	}
	return n * page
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
