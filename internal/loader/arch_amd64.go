//go:build amd64

package loader

import "debug/elf"

const (
	elfMachine      = elf.EM_X86_64
	defaultPlatform = "x86_64"
)
