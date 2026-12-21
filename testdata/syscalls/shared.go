package main

import (
	"bytes"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func init() { checks["sharedfiles"] = checkSharedFiles }

// memFree is MemFree of /proc/meminfo, in bytes.
func memFree() int64 {
	b, err := os.ReadFile("/proc/meminfo")
	must(err)
	for _, l := range strings.Split(string(b), "\n") {
		var kb int64
		if _, err := fmt.Sscanf(l, "MemFree: %d kB", &kb); err == nil {
			return kb << 10
		}
	}
	panic("no MemFree")
}

// checkSharedFiles maps files shared and lets go of them. What was stored
// through a mapping is in the file once the last mapping is gone, and the
// memory of the mappings is given back: files mapped once and removed do not
// add up.
func checkSharedFiles() {
	const size = 64 << 10
	f, err := os.Create("/tmp/shared")
	must(err)
	must(f.Truncate(size))
	m, err := unix.Mmap(int(f.Fd()), 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	must(err)
	for i := range m {
		m[i] = byte(i % 251)
	}
	must(unix.Munmap(m)) // no msync
	f.Close()
	b, err := os.ReadFile("/tmp/shared")
	must(err)
	want := make([]byte, size)
	for i := range want {
		want[i] = byte(i % 251)
	}
	check(bytes.Equal(b, want), "stores through a mapping not in the file after munmap")
	f, err = os.Open("/tmp/shared")
	must(err)
	m, err = unix.Mmap(int(f.Fd()), 0, size, unix.PROT_READ, unix.MAP_SHARED)
	must(err)
	check(bytes.Equal(m, want), "a mapping made again does not show the stores")
	must(unix.Munmap(m))
	f.Close()

	// 64 files of 1 MiB each, mapped, read, unmapped and removed.
	const big, n = 1 << 20, 64
	before := memFree()
	for i := range n {
		name := fmt.Sprintf("/tmp/shared%d", i)
		must(os.WriteFile(name, bytes.Repeat([]byte{byte(i)}, big), 0o600))
		for _, write := range []bool{false, true} {
			flags, prot := os.O_RDONLY, unix.PROT_READ
			if write {
				flags, prot = os.O_RDWR, unix.PROT_READ|unix.PROT_WRITE
			}
			f, err := os.OpenFile(name, flags, 0)
			must(err)
			m, err := unix.Mmap(int(f.Fd()), 0, big, prot, unix.MAP_SHARED)
			must(err)
			// Every page holds byte(i); say which do not, and what the
			// file has there.
			bad, first := 0, -1
			for j := 0; j < big; j += 4096 {
				if m[j] != byte(i) {
					if first < 0 {
						first = j
					}
					bad++
				}
			}
			if bad > 0 {
				b, _ := os.ReadFile(name)
				check(false, "file %d (written %v): %d pages wrong, the first at %#x shows %d where the file has %d", i, write, bad, first, m[first], b[first])
			}
			must(unix.Munmap(m))
			f.Close()
		}
		must(os.Remove(name))
	}
	lost := before - memFree()
	check(lost < 8<<20, "%d MiB lost to %d files mapped and removed", lost>>20, n)
}

