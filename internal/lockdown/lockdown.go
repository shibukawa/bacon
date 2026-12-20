// Package lockdown confines the process that runs a container (package
// shim) before guest code runs, so that a guest that took over the process
// through a bug of bacon's gets little more than the container had.
//
// On Linux, Landlock limits the files it can reach to the container's own,
// the image layers and what it binds, and a seccomp filter takes away system
// calls that bacon never makes (namespaces, mounts, tracing other processes,
// kernel modules, BPF...). It applies to every thread of the process and to
// the processes it starts (the stubs of the KVM-less backends).
//
// On macOS, a Seatbelt profile (sandbox_init) limits the files the same way,
// and the programs it may start; it too applies to the processes it starts
// (the stubs of the backend without Hypervisor.framework).
//
// On Windows the server starts the process with a restricted token (Prepare),
// which the user's files do not let in; the server opens those of the bind
// mounts for it (package vfs). The process itself then gives up starting
// programs and DLLs from elsewhere.
package lockdown

import "os"

// Policy says what the confined process may still do.
type Policy struct {
	Read    []string // files, and directories with everything beneath, to read
	Write   []string // to read, write, create, remove, truncate
	Devices []string // device files, or directories of them, to read, write and ioctl
	Sockets []string // Unix sockets (or directories of them) to connect to
	Exec    bool     // may start programs (the stubs of systrap and ptrace, from memfds)
	Ptrace  bool     // may trace its own children (the ptrace backend)
	Run     []string // with Exec: programs, and directories of them, that it may start besides memfds (the GPU helper)
	Offline bool     // may not make sockets but Unix ones (the GPU helper)

	// Programs are the only programs that it may start on macOS
	// (virglrenderer's render server); they are also readable.
	Programs []string
	// Stubs are programs that it may start on macOS, which may then do next
	// to nothing but load (bacon-stub, which guest code runs in).
	Stubs []string
}

// Disabled reports whether BACON_LOCKDOWN=off asks not to confine.
func Disabled() bool { return os.Getenv("BACON_LOCKDOWN") == "off" }

// Required reports whether BACON_LOCKDOWN=require asks to fail rather than
// run unconfined.
func Required() bool { return os.Getenv("BACON_LOCKDOWN") == "require" }
