// Package lockdown confines the process that runs a container (package
// shim) before guest code runs, so that a guest that took over the process
// through a bug of bacon's gets little more than the container had: Landlock
// limits the files it can reach to the container's own, the image layers and
// what it binds, and a seccomp filter takes away system calls that bacon
// never makes (namespaces, mounts, tracing other processes, kernel modules,
// BPF...). It applies to every thread of the process and to the processes it
// starts (the stubs of the KVM-less backends).
package lockdown

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Policy says what the confined process may still do.
type Policy struct {
	Read    []string // files, and directories with everything beneath, to read
	Write   []string // to read, write, create, remove, truncate
	Devices []string // device files to read, write and ioctl
	Sockets []string // Unix sockets (or directories of them) to connect to
	Exec    bool     // may start programs (the stubs of systrap and ptrace, from memfds)
	Ptrace  bool     // may trace its own children (the ptrace backend)
}

// Status is what Apply could put in place.
type Status struct {
	Landlock int  // ABI version, 0: none
	Seccomp  bool // the filter
}

func (s Status) String() string {
	l := "no Landlock"
	if s.Landlock > 0 {
		l = fmt.Sprintf("Landlock ABI %d", s.Landlock)
	}
	if s.Seccomp {
		return l + " + seccomp"
	}
	return l
}

// Access rights of Landlock (linux/landlock.h).
const (
	fsExecute     = 1 << 0
	fsWriteFile   = 1 << 1
	fsReadFile    = 1 << 2
	fsReadDir     = 1 << 3
	fsRemoveDir   = 1 << 4
	fsRemoveFile  = 1 << 5
	fsMakeChar    = 1 << 6
	fsMakeDir     = 1 << 7
	fsMakeReg     = 1 << 8
	fsMakeSock    = 1 << 9
	fsMakeFifo    = 1 << 10
	fsMakeBlock   = 1 << 11
	fsMakeSym     = 1 << 12
	fsRefer       = 1 << 13 // ABI 2
	fsTruncate    = 1 << 14 // ABI 3
	fsIoctlDev    = 1 << 15 // ABI 5
	fsResolveUnix = 1 << 16 // connect to a Unix socket by path

	fsFileOnly = fsExecute | fsWriteFile | fsReadFile | fsTruncate | fsIoctlDev | fsResolveUnix

	scopeAbstractUnix = 1 << 0 // ABI 6
	scopeSignal       = 1 << 1

	createRulesetVersion = 1 << 0
	restrictSelfTsync    = 1 << 3
	restrictSelfNNP      = 1 << 4
	ruleTypePathBeneath  = 1
)

type rulesetAttr struct {
	handledFS, handledNet, scoped uint64
}

type pathBeneath struct {
	allowed  uint64
	parentFd int32
}

// Apply confines the process with p, as far as the kernel can. Without
// Landlock or seccomp it confines it with what there is and says so in
// the Status; an error means that it may be confined in part.
func Apply(p Policy) (Status, error) {
	var st Status
	abi, err := landlockABI()
	if err == nil && abi > 0 {
		if err := applyLandlock(abi, p); err != nil {
			return st, fmt.Errorf("lockdown: Landlock: %w", err)
		}
		st.Landlock = abi
	} else if err := allThreads(unix.SYS_PRCTL, unix.PR_SET_NO_NEW_PRIVS, 1, 0); err != nil {
		return st, fmt.Errorf("lockdown: no_new_privs: %w", err)
	}
	switch err := applySeccomp(p); err {
	case nil:
		st.Seccomp = true
	case errNoSeccomp:
	default:
		return st, fmt.Errorf("lockdown: seccomp: %w", err)
	}
	return st, nil
}

var errNoSeccomp = errors.New("no seccomp filter for this architecture")

func landlockABI() (int, error) {
	r, _, e := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, createRulesetVersion)
	if e != 0 {
		return 0, e
	}
	return int(r), nil
}

func applyLandlock(abi int, p Policy) error {
	handled := uint64(fsExecute | fsWriteFile | fsReadFile | fsReadDir | fsRemoveDir | fsRemoveFile |
		fsMakeChar | fsMakeDir | fsMakeReg | fsMakeSock | fsMakeFifo | fsMakeBlock | fsMakeSym)
	if abi >= 2 {
		handled |= fsRefer
	}
	if abi >= 3 {
		handled |= fsTruncate
	}
	if abi >= 5 {
		handled |= fsIoctlDev
	}
	var scoped uint64
	if abi >= 6 {
		scoped = scopeAbstractUnix | scopeSignal
	}
	// Connecting to Unix sockets by path is a newer right: tried, and left
	// out if the kernel does not know it.
	fd, err := createRuleset(handled|fsResolveUnix, scoped)
	if err == unix.EINVAL {
		fd, err = createRuleset(handled, scoped)
	} else if err == nil {
		handled |= fsResolveUnix
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	read := uint64(fsReadFile | fsReadDir)
	write := read | fsWriteFile | fsRemoveDir | fsRemoveFile | fsMakeDir | fsMakeReg | fsMakeSock |
		fsMakeFifo | fsMakeSym | fsRefer | fsTruncate
	dev := uint64(fsReadFile | fsWriteFile | fsIoctlDev)
	for _, r := range []struct {
		paths  []string
		access uint64
	}{{p.Read, read}, {p.Write, write}, {p.Devices, dev}, {p.Sockets, fsResolveUnix | read}} {
		for _, path := range r.paths {
			if err := addRule(fd, path, r.access&handled); err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
		}
	}
	// All threads at once where the kernel can; else each thread (which
	// Go can do only without cgo). The kernel checks no_new_privs of the
	// calling thread before the flags: without it, a kernel that does not
	// know them would fail with EPERM rather than EINVAL.
	e := unix.EINVAL
	if !noTsync {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
			return err
		}
		_, _, e = unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(fd), restrictSelfTsync|restrictSelfNNP, 0)
	}
	if e == 0 {
		return nil
	}
	if e != unix.EINVAL {
		return e
	}
	if err := allThreads(unix.SYS_PRCTL, unix.PR_SET_NO_NEW_PRIVS, 1, 0); err != nil {
		return err
	}
	return allThreads(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(fd), 0, 0)
}

// noTsync makes applyLandlock confine each thread as without
// LANDLOCK_RESTRICT_SELF_TSYNC (tests).
var noTsync bool

func createRuleset(fs, scoped uint64) (int, error) {
	attr := rulesetAttr{handledFS: fs, scoped: scoped}
	size := unsafe.Sizeof(attr)
	if scoped == 0 {
		size = 16 // before ABI 6 the kernel takes no scope field
	}
	r, _, e := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), size, 0)
	if e != 0 {
		return -1, e
	}
	return int(r), nil
}

// addRule allows access beneath path; a missing path has no rule.
func addRule(ruleset int, path string, access uint64) error {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		access &= fsFileOnly
	}
	if access == 0 {
		return nil
	}
	attr := pathBeneath{allowed: access, parentFd: int32(fd)}
	// struct landlock_path_beneath_attr is packed: 12 bytes.
	_, _, e := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, uintptr(ruleset), ruleTypePathBeneath, uintptr(unsafe.Pointer(&attr)), 0, 0, 0)
	if e != 0 {
		return e
	}
	return nil
}

// allThreads makes a system call on every thread of the process.
func allThreads(nr, a1, a2, a3 uintptr) error {
	if _, _, e := syscall.AllThreadsSyscall(nr, a1, a2, a3); e != 0 {
		return e
	}
	return nil
}

// Disabled reports whether BACON_LOCKDOWN=off asks not to confine.
func Disabled() bool { return os.Getenv("BACON_LOCKDOWN") == "off" }

// Required reports whether BACON_LOCKDOWN=require asks to fail rather than
// run unconfined.
func Required() bool { return os.Getenv("BACON_LOCKDOWN") == "require" }
