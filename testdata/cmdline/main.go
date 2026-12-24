// Command cmdline checks /proc/self/cmdline: it is what is in the memory of
// argv now, as on Linux, so a program that writes over its argv strings, as
// Android's zygote names its children, is seen by its new name (ps, pidof).
package main

import (
	"bytes"
	"fmt"
	"os"
	"unsafe"
)

func main() {
	read := func() []byte {
		b, err := os.ReadFile("/proc/self/cmdline")
		if err != nil {
			fmt.Println("read:", err)
			os.Exit(1)
		}
		return b
	}
	if got, want := read(), []byte("/cmdline\x00two\x00"); !bytes.Equal(got, want) {
		fmt.Printf("before: %q, want %q\n", got, want)
		os.Exit(1)
	}
	// os.Args' strings are the bytes on the stack that exec put there.
	area := unsafe.Slice(unsafe.StringData(os.Args[0]), len("/cmdline\x00two"))
	copy(area, "renamed")
	for i := len("renamed"); i < len(area); i++ {
		area[i] = 0
	}
	if got := read(); !bytes.HasPrefix(got, []byte("renamed\x00")) {
		fmt.Printf("after: %q, want renamed and NULs\n", got)
		os.Exit(1)
	}
	fmt.Println("ok")
}
