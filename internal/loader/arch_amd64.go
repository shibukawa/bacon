//go:build amd64

package loader

import "debug/elf"

const (
	elfMachine      = elf.EM_X86_64
	defaultPlatform = "x86_64"
	pieBase         = 0x0000_5555_5555_4000
	interpBase      = 0x0000_7FFF_F7FC_0000
)
