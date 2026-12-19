// Command auxv checks /proc/self/auxv: the auxiliary vector the program
// started with, as golang.org/x/sys/cpu reads it to find the CPU's features.
package main

import (
	"encoding/binary"
	"fmt"
	"os"
)

const (
	atNull   = 0
	atPagesz = 6
	atEntry  = 9
	atHWCap  = 16
	atRandom = 25
)

func main() {
	b, err := os.ReadFile("/proc/self/auxv")
	if err != nil {
		fail("%v", err)
	}
	if len(b) == 0 || len(b)%16 != 0 {
		fail("length %d", len(b))
	}
	seen := map[uint64]uint64{}
	for i := 0; i < len(b); i += 16 {
		tag, val := binary.LittleEndian.Uint64(b[i:]), binary.LittleEndian.Uint64(b[i+8:])
		if tag == atNull {
			if i != len(b)-16 {
				fail("AT_NULL at %d of %d", i, len(b))
			}
			break
		}
		seen[tag] = val
	}
	if p := seen[atPagesz]; p != uint64(os.Getpagesize()) {
		fail("AT_PAGESZ %d, page size %d", p, os.Getpagesize())
	}
	for _, t := range []uint64{atEntry, atHWCap, atRandom} {
		if seen[t] == 0 {
			fail("no tag %d", t)
		}
	}
	fmt.Println("ok")
}

func fail(f string, a ...any) {
	fmt.Fprintf(os.Stderr, f+"\n", a...)
	os.Exit(1)
}
