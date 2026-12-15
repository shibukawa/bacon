//go:build unix

package main

import (
	"fmt"
	"os"
	"syscall"
)

// execProgram replaces this process with path, so that the terminal and
// signals go to it directly. It returns only if that fails.
func execProgram(path string, args, env []string) int { return execAs(path, path, args, env) }

// execAs is execProgram with argv0 as the name the program gets.
func execAs(path, argv0 string, args, env []string) int {
	err := syscall.Exec(path, append([]string{argv0}, args...), env)
	fmt.Fprintln(os.Stderr, "bacon:", err)
	return 1
}
