package lockdown

import (
	"errors"
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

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
	// All threads at once where the kernel can. Kernels that can may not
	// know the flag for no_new_privs yet: the other threads get it from the
	// calling one then.
	if abi >= 8 && !noTsync {
		for _, flags := range []uintptr{restrictSelfTsync | restrictSelfNNP, restrictSelfTsync} {
			if err := landlock(handled, scoped, p, func(fd int) error { return restrictAll(fd, flags) }); err != unix.EINVAL {
				return err
			}
		}
	}
	// Else each thread, and each then has a domain of its own: one could not
	// signal the stubs that another has started.
	if p.Exec {
		scoped &^= scopeSignal
	}
	return landlock(handled, scoped, p, func(fd int) error {
		if err := allThreads(unix.SYS_PRCTL, unix.PR_SET_NO_NEW_PRIVS, 1, 0); err != nil {
			return err
		}
		return allThreads(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(fd), 0, 0)
	})
}

// landlock makes the ruleset for p and has restrict apply it.
func landlock(handled, scoped uint64, p Policy, restrict func(fd int) error) error {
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
	dev := read | fsWriteFile | fsIoctlDev
	for _, r := range []struct {
		paths  []string
		access uint64
	}{{p.Read, read}, {p.Write, write}, {p.Devices, dev}, {p.Sockets, fsResolveUnix | read}, {p.Run, fsExecute | read}} {
		for _, path := range r.paths {
			if err := addRule(fd, path, r.access&handled); err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
		}
	}
	return restrict(fd)
}

// restrictAll confines all threads of the process with the ruleset fd.
func restrictAll(fd int, flags uintptr) error {
	// The kernel checks no_new_privs of the calling thread before the
	// flags.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	if _, _, e := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(fd), flags, 0); e != 0 {
		return e
	}
	return nil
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
