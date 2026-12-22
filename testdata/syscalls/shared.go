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

	// 64 files of 1 MiB each, mapped, read, unmapped and removed. MemFree
	// counts this program's heap too: the data of the files is one buffer,
	// made before, not 64 MiB of garbage that the heap may grow for.
	const big, n = 1 << 20, 64
	data := make([]byte, big)
	before := memFree()
	for i := range n {
		name := fmt.Sprintf("/tmp/shared%d", i)
		for j := range data {
			data[j] = byte(i)
		}
		must(os.WriteFile(name, data, 0o600))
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

func init() { checks["madvfree"] = checkMadvFree }

// checkMadvFree gives memory back with MADV_FREE: private anonymous pages
// go (and read as zeros), those of a shared mapping keep what they hold.
func checkMadvFree() {
	const size = 16 << 20
	m, err := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	must(err)
	for i := 0; i < size; i += 4096 {
		m[i] = 1
	}
	before := memFree()
	must(unix.Madvise(m, unix.MADV_FREE))
	check(memFree()-before >= size/2, "MADV_FREE gave back %d KiB of %d", (memFree()-before)>>10, size>>10)
	check(m[0] == 0 && m[size-4096] == 0, "a page given back does not read as zeros")
	m[0] = 2 // still mapped
	check(m[0] == 2, "page not writable after MADV_FREE")

	s, err := unix.Mmap(-1, 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED|unix.MAP_ANON)
	must(err)
	s[0] = 7
	unix.Madvise(s, unix.MADV_FREE) // EINVAL in Linux
	check(s[0] == 7, "MADV_FREE lost what a shared mapping holds")
}
