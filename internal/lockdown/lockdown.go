// Package lockdown confines the process that runs a container (package
// shim) before guest code runs, so that a guest that took over the process
// through a bug of bacon's gets little more than the container had.
//
// On Linux, Landlock limits the files it can reach to the container's own,
// the image layers and what it binds, and a seccomp filter takes away system
// calls that bacon never makes (namespaces, mounts, tracing other processes,
// kernel modules, BPF...). On macOS, a Seatbelt profile (sandbox_init) limits
// the files the same way, and the programs it may start. Either applies to
// every thread of the process and to the processes it starts (the stubs of
// the backends without a hypervisor). Other systems have no confinement yet.
package lockdown

import (
	"errors"
	"os"
)

// Policy says what the confined process may still do.
type Policy struct {
	Read    []string // files, and directories with everything beneath, to read
	Write   []string // to read, write, create, remove, truncate
	Devices []string // device files to read, write and ioctl
	Sockets []string // Unix sockets (or directories of them) to connect to
	Exec    bool     // may start programs (Linux: the stubs of systrap and ptrace, from memfds)
	Ptrace  bool     // may trace its own children (the ptrace backend)

	// Programs are the only programs that it may start (macOS:
	// virglrenderer's render server); they are also readable.
	Programs []string
	// Stubs are programs that it may start, which may then do next to
	// nothing but load (macOS: bacon-stub, which guest code runs in).
	Stubs []string
}

// ErrUnsupported is returned by Apply where bacon cannot confine processes.
var ErrUnsupported = errors.New("lockdown: confinement is not implemented on this system")

// Disabled reports whether BACON_LOCKDOWN=off asks not to confine.
func Disabled() bool { return os.Getenv("BACON_LOCKDOWN") == "off" }

// Required reports whether BACON_LOCKDOWN=require asks to fail rather than
// run unconfined.
func Required() bool { return os.Getenv("BACON_LOCKDOWN") == "require" }
