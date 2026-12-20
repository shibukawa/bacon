//go:build !windows

package lockdown

import "os/exec"

// On other systems than Windows a process confines itself (Apply).

// Process is a process of a container that Prepare confines from its start.
type Process struct {
	Root     string
	Write    []string
	Programs []string
}

// Prepare does nothing here.
func Prepare(*exec.Cmd, Process) (done func(), err error) { return func() {}, nil }

// HypervisorToken does nothing here.
func HypervisorToken(int, Process) (uint64, error) { return 0, nil }

// GrantCopy does nothing here.
func GrantCopy(from, dir string) error { return nil }

// Inherit does nothing here.
func Inherit(string) error { return nil }

// Confined is only used on Windows.
func Confined() bool { return false }
