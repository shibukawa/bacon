package lockdown

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// denied are the system calls that the confined process never makes, nor its
// stubs: they fail with EPERM. Most need privileges that bacon does not have;
// the filter is for those that a user has, and for kernel attack surface.
var denied = []uint32{
	unix.SYS_UNSHARE, unix.SYS_SETNS, // namespaces (clone: see below)
	unix.SYS_MOUNT, unix.SYS_UMOUNT2, unix.SYS_PIVOT_ROOT, unix.SYS_CHROOT,
	unix.SYS_OPEN_TREE, unix.SYS_MOVE_MOUNT, unix.SYS_FSOPEN, unix.SYS_FSCONFIG,
	unix.SYS_FSMOUNT, unix.SYS_FSPICK, unix.SYS_MOUNT_SETATTR,
	unix.SYS_PROCESS_VM_READV, unix.SYS_PROCESS_VM_WRITEV, unix.SYS_PIDFD_GETFD, unix.SYS_KCMP,
	unix.SYS_BPF, unix.SYS_PERF_EVENT_OPEN, unix.SYS_USERFAULTFD,
	unix.SYS_KEYCTL, unix.SYS_ADD_KEY, unix.SYS_REQUEST_KEY,
	unix.SYS_INIT_MODULE, unix.SYS_FINIT_MODULE, unix.SYS_DELETE_MODULE,
	unix.SYS_KEXEC_LOAD, unix.SYS_KEXEC_FILE_LOAD, unix.SYS_REBOOT,
	unix.SYS_SWAPON, unix.SYS_SWAPOFF, unix.SYS_ACCT, unix.SYS_QUOTACTL, unix.SYS_SYSLOG,
	unix.SYS_OPEN_BY_HANDLE_AT, unix.SYS_NAME_TO_HANDLE_AT,
	unix.SYS_IO_URING_SETUP, unix.SYS_IO_URING_ENTER, unix.SYS_IO_URING_REGISTER,
	unix.SYS_PERSONALITY, unix.SYS_IOPL, unix.SYS_IOPERM, unix.SYS_VHANGUP,
}

// cloneNamespaces are the flags of clone that make namespaces.
const cloneNamespaces = unix.CLONE_NEWNS | unix.CLONE_NEWCGROUP | unix.CLONE_NEWUTS | unix.CLONE_NEWIPC |
	unix.CLONE_NEWUSER | unix.CLONE_NEWPID | unix.CLONE_NEWNET | unix.CLONE_NEWTIME

func filter(p Policy) []unix.SockFilter {
	ld := func(off uint32) unix.SockFilter {
		return unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: off}
	}
	ret := func(k uint32) unix.SockFilter { return unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: k} }
	jeq := func(k uint32, jt, jf uint8) unix.SockFilter {
		return unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: k, Jt: jt, Jf: jf}
	}
	eperm := unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)
	enosys := unix.SECCOMP_RET_ERRNO | uint32(unix.ENOSYS)
	nrs := append([]uint32(nil), denied...)
	if !p.Exec {
		nrs = append(nrs, unix.SYS_EXECVE, unix.SYS_EXECVEAT)
	}
	if !p.Ptrace {
		nrs = append(nrs, unix.SYS_PTRACE)
	}
	// struct seccomp_data: nr at 0, arch at 4, args at 16 (8 bytes each).
	f := []unix.SockFilter{
		ld(4),
		jeq(unix.AUDIT_ARCH_X86_64, 1, 0),
		// 32-bit and x32 system calls have other numbers, which the list
		// would not catch. ENOSYS, not a kill: in a stub of systrap, the
		// guest's attempt goes to bacon (the stub's filter traps it, and a
		// trap wins over an error).
		ret(enosys),
		ld(0),
		{Code: unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K, K: 0x4000_0000, Jt: 0, Jf: 1},
		ret(enosys),
		jeq(unix.SYS_CLONE3, 0, 1),
		ret(enosys), // its flags are in memory: Go falls back to clone
		jeq(unix.SYS_CLONE, 0, 4),
		ld(16), // flags, low half
		{Code: unix.BPF_ALU | unix.BPF_AND | unix.BPF_K, K: cloneNamespaces},
		jeq(0, 1, 0),
		ret(eperm),
		ld(0),
	}
	for _, nr := range nrs {
		f = append(f, jeq(nr, 0, 1), ret(eperm))
	}
	return append(f, ret(unix.SECCOMP_RET_ALLOW))
}

func applySeccomp(p Policy) error {
	f := filter(p)
	prog := unix.SockFprog{Len: uint16(len(f)), Filter: &f[0]}
	// TSYNC: on every thread of the process.
	_, _, e := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&prog)))
	if e != 0 {
		return e
	}
	return nil
}
