//go:build arm64

package loader

import "debug/elf"

const (
	elfMachine      = elf.EM_AARCH64
	defaultPlatform = "aarch64"
	pieBase         = 0x0000_AAAA_AAAA_0000
	interpBase      = 0x0000_FFFF_B7F0_0000
)
