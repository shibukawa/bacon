//go:build arm64

package loader

import "debug/elf"

const (
	elfMachine      = elf.EM_AARCH64
	defaultPlatform = "aarch64"
)
