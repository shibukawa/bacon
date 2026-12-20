//go:build !windows

package container

import "os/exec"

// Prepare has nothing to do: the process confines itself (Confine).
func Prepare(cmd *exec.Cmd, root, id string, write []string) (done func(), err error) {
	return func() {}, nil
}

// Started has nothing to do.
func Started(pid int) (release func(), err error) { return func() {}, nil }

// HypervisorToken is only needed on Windows.
func HypervisorToken(pid int, root, id string, write []string) (uint64, error) { return 0, nil }
