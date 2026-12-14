//go:build unix

package main

import (
	"os"
	"syscall"

	"github.com/shibukawa/bacon/internal/procname"
)

// runNamed runs this command line again in a process named after the image.
// Here the process becomes it (exec): it keeps its ID, terminal and signals,
// so no parent has to wait. It returns only if that fails.
func runNamed(root, name string) (int, bool) {
	exe, err := procname.Exe(root, name)
	if err != nil {
		return 0, false
	}
	if self, err := os.Executable(); err != nil || exe == self {
		return 0, false
	}
	syscall.Exec(exe, append([]string{exe}, os.Args[1:]...), os.Environ())
	return 0, false
}
