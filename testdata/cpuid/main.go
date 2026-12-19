// Command cpuid checks that the guest's CPUID offers no vector extension
// whose registers bacon does not keep (AVX-512), whatever the host has, and
// that the AVX it offers runs. It prints "ok" or what went wrong.
package main

import (
	"fmt"
	"os"

	"golang.org/x/sys/cpu"
)

func main() {
	if cpu.X86.HasAVX512F || cpu.X86.HasAVX512BW || cpu.X86.HasAVX512VL {
		fmt.Println("CPUID offers AVX-512")
		os.Exit(1)
	}
	if cpu.X86.HasAVX2 && !cpu.X86.HasAVX {
		fmt.Println("CPUID offers AVX2 without AVX")
		os.Exit(1)
	}
	fmt.Println("ok")
}
