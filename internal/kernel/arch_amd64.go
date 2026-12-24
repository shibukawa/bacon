package kernel

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/cpu"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
)

const (
	unameMachine = "x86_64"
	elfPlatform  = "x86_64"
	// AT_HWCAP on x86 is CPUID.1:EDX. Advertise a common baseline
	// (fpu..sse2); programs probe CPUID themselves for anything newer.
	defaultHWCap = 0x178BFBFF
	// mmapArchFlags are the flags of mmap that this architecture has besides
	// the generic ones: MAP_32BIT (ART's low_4gb).
	mmapArchFlags = mm.MAP_32BIT
)

// struct epoll_event is packed on x86_64: u32 events + u64 data = 12 bytes.
const (
	epollEventSize = 12
	epollDataOff   = 4
)

// archClone decodes clone(flags, newsp, parent_tid, child_tid, tls).
func (t *Thread) archClone(flags, newsp, ptid, ctid, tls uint64) uint64 {
	return t.sysClone(flags, newsp, ptid, tls, ctid)
}

// encodeStat lays out struct stat (x86_64, 144 bytes).
func encodeStat(s Stat) []byte {
	b := make([]byte, 144)
	le := binary.LittleEndian
	le.PutUint64(b[0:], s.Dev)
	le.PutUint64(b[8:], s.Ino)
	le.PutUint64(b[16:], uint64(s.Nlink))
	le.PutUint32(b[24:], s.Mode)
	le.PutUint32(b[28:], s.UID)
	le.PutUint32(b[32:], s.GID)
	le.PutUint64(b[40:], s.Rdev)
	le.PutUint64(b[48:], uint64(s.Size))
	le.PutUint64(b[56:], uint64(s.Blksize))
	le.PutUint64(b[64:], uint64(s.Blocks))
	le.PutUint64(b[72:], uint64(s.Atime/1e9))
	le.PutUint64(b[80:], uint64(s.Atime%1e9))
	le.PutUint64(b[88:], uint64(s.Mtime/1e9))
	le.PutUint64(b[96:], uint64(s.Mtime%1e9))
	le.PutUint64(b[104:], uint64(s.Ctime/1e9))
	le.PutUint64(b[112:], uint64(s.Ctime%1e9))
	return b
}

// vectorFlags returns the cpuinfo flags of what the guest has beyond SSE.
func vectorFlags(m *vm.Machine) string {
	flags := ""
	add := func(has bool, f string) {
		if has {
			flags += " " + f
		}
	}
	// With NoAVX or without XSAVE, HasAVX is false although the CPU has it.
	avx := m.HasAVX()
	add(avx, "xsave avx")
	add(avx && cpu.X86.HasF16C, "f16c")
	add(avx && cpu.X86.HasFMA, "fma")
	add(cpu.X86.HasBMI1, "bmi1")
	add(avx && cpu.X86.HasAVX2, "avx2")
	add(cpu.X86.HasBMI2, "bmi2")
	return flags
}

func cpuinfo(m *vm.Machine) string {
	flags := vectorFlags(m)
	var sb strings.Builder
	for i := 0; i < runtime.NumCPU(); i++ {
		fmt.Fprintf(&sb, "processor\t: %d\nvendor_id\t: GenuineIntel\ncpu family\t: 6\nmodel\t\t: 0\nmodel name\t: bacon virtual CPU\nstepping\t: 0\ncpu MHz\t\t: 2000.000\ncache size\t: 0 KB\nphysical id\t: 0\nsiblings\t: %d\ncore id\t\t: %d\ncpu cores\t: %d\nfpu\t\t: yes\nfpu_exception\t: yes\ncpuid level\t: 13\nwp\t\t: yes\nflags\t\t: fpu vme de pse tsc msr pae mce cx8 apic sep mtrr pge mca cmov pat pse36 clflush mmx fxsr sse sse2 ht syscall nx lm constant_tsc pni ssse3 cx16 sse4_1 sse4_2 popcnt%s\nbogomips\t: 4000.00\nclflush size\t: 64\naddress sizes\t: 39 bits physical, 48 bits virtual\n\n",
			i, runtime.NumCPU(), i, runtime.NumCPU(), flags)
	}
	return sb.String()
}

const (
	archSetGS = 0x1001
	archSetFS = 0x1002
	archGetFS = 0x1003

	archGetCPUID = 0x1011
	archSetCPUID = 0x1012
	archGetGS    = 0x1004
)

// archSyscall handles system calls that only exist on x86_64: arch_prctl and
// the legacy (non-*at) variants, mapped onto their modern equivalents.
func (t *Thread) archSyscall(nr, a0, a1, a2, a3, a4, a5 uint64) (uint64, bool) {
	i := func(v uint64) int { return int(int32(v)) }
	cwd := uint64(0xFFFFFFFFFFFFFF9C) // AT_FDCWD
	switch nr {
	case SYS_ARCH_PRCTL:
		return t.sysArchPrctl(i(a0), a1), true
	case SYS_OPEN:
		return t.sysOpenat(AT_FDCWD, a0, i(a1), uint32(a2)), true
	case SYS_CREAT:
		return t.sysOpenat(AT_FDCWD, a0, O_CREAT|O_WRONLY|O_TRUNC, uint32(a1)), true
	case SYS_STAT:
		return t.sysNewfstatat(AT_FDCWD, a0, a1, 0), true
	case SYS_LSTAT:
		return t.sysNewfstatat(AT_FDCWD, a0, a1, AT_SYMLINK_NOFOLLOW), true
	case SYS_ACCESS:
		return t.sysFaccessat(AT_FDCWD, a0, i(a1), 0), true
	case SYS_PIPE:
		return t.sysPipe2(a0, 0), true
	case SYS_DUP2:
		if a0 == a1 {
			f, err := t.getFile(i(a0))
			if err != nil {
				return errno(err), true
			}
			f.DecRef()
			return a1, true
		}
		return t.sysDup3(i(a0), i(a1), 0), true
	case SYS_POLL:
		timeout := time.Duration(-1)
		if ms := i(a2); ms >= 0 {
			timeout = time.Duration(ms) * time.Millisecond
		}
		return t.ppoll(a0, a1, timeout, 0), true
	case SYS_SELECT:
		timeout := time.Duration(-1)
		if a4 != 0 {
			var b [16]byte
			if err := t.P.MM.CopyIn(a4, b[:]); err != nil {
				return errno(EFAULT), true
			}
			timeout = time.Duration(int64(binary.LittleEndian.Uint64(b[0:])))*time.Second +
				time.Duration(int64(binary.LittleEndian.Uint64(b[8:])))*time.Microsecond
			if timeout < 0 {
				return errno(EINVAL), true
			}
		}
		return t.pselect(i(a0), a1, a2, a3, timeout, 0), true
	case SYS_GETDENTS:
		return t.getdents(i(a0), a1, a2, true), true
	case SYS_RENAME:
		return t.sysRenameat2(AT_FDCWD, a0, AT_FDCWD, a1, 0), true
	case SYS_MKDIR:
		return t.sysMkdirat(AT_FDCWD, a0, uint32(a1)), true
	case SYS_RMDIR:
		return t.sysUnlinkat(AT_FDCWD, a0, AT_REMOVEDIR), true
	case SYS_LINK:
		return t.sysLinkat(AT_FDCWD, a0, AT_FDCWD, a1, 0), true
	case SYS_UNLINK:
		return t.sysUnlinkat(AT_FDCWD, a0, 0), true
	case SYS_SYMLINK:
		return t.sysSymlinkat(a0, AT_FDCWD, a1), true
	case SYS_READLINK:
		return t.sysReadlinkat(AT_FDCWD, a0, a1, a2), true
	case SYS_CHMOD:
		r, _ := t.fsSyscall(SYS_FCHMODAT, cwd, a0, a1, 0, 0, 0)
		return r, true
	case SYS_CHOWN:
		r, _ := t.fsSyscall(SYS_FCHOWNAT, cwd, a0, a1, a2, 0, 0)
		return r, true
	case SYS_LCHOWN:
		r, _ := t.fsSyscall(SYS_FCHOWNAT, cwd, a0, a1, a2, AT_SYMLINK_NOFOLLOW, 0)
		return r, true
	case SYS_MKNOD:
		return t.sysMknodat(AT_FDCWD, a0, uint32(a1), a2), true
	case SYS_UTIMES, SYS_FUTIMESAT, SYS_UTIME:
		return t.sysUtimesLegacy(nr, a0, a1, a2), true
	case SYS_GETPGRP:
		return uint64(t.P.PGID), true
	case SYS_EPOLL_CREATE:
		if i(a0) <= 0 {
			return errno(EINVAL), true
		}
		return t.sysEpollCreate(0), true
	case SYS_EPOLL_WAIT:
		return t.sysEpollWait(i(a0), a1, i(a2), i(a3), 0, -2), true
	case SYS_INOTIFY_INIT:
		return t.sysInotifyInit(0), true
	case SYS_SIGNALFD:
		return t.sysSignalfd(i(a0), a1, a2, 0), true
	case SYS_EVENTFD:
		return t.sysEventfd(uint32(a0), 0), true
	case SYS_FORK:
		return t.doClone(cloneArgs{exitSignal: SIGCHLD}), true
	case SYS_VFORK:
		return t.doClone(cloneArgs{flags: CLONE_VM | CLONE_VFORK, exitSignal: SIGCHLD}), true
	case SYS_PAUSE:
		for !t.Interrupted() {
			t.Block(nil, -1)
		}
		return errno(ERESTARTNOHAND), true
	case SYS_ALARM:
		return t.alarm(a0), true
	case SYS_TIME:
		now := uint64(time.Now().Unix())
		if a0 != 0 {
			var b [8]byte
			binary.LittleEndian.PutUint64(b[:], now)
			if err := t.P.MM.CopyOut(a0, b[:]); err != nil {
				return errno(EFAULT), true
			}
		}
		return now, true
	case SYS_SET_THREAD_AREA, SYS_GET_THREAD_AREA, SYS_IOPL, SYS_IOPERM:
		return errno(ENOSYS), true
	}
	return 0, false
}

func (t *Thread) sysArchPrctl(code int, addr uint64) uint64 {
	v := t.vcpu
	putU64 := func(val uint64, err error) uint64 {
		if err != nil {
			return errno(EIO)
		}
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], val)
		return errno(t.P.MM.CopyOut(addr, b[:]))
	}
	switch code {
	case archSetFS:
		if addr >= 0x0000_8000_0000_0000 {
			return errno(EPERM)
		}
		return errno(v.SetFSBase(addr))
	case archSetGS:
		if addr >= 0x0000_8000_0000_0000 {
			return errno(EPERM)
		}
		return errno(v.SetGSBase(addr))
	case archGetFS:
		return putU64(v.FSBase())
	case archGetGS:
		return putU64(v.GSBase())
	case archGetCPUID:
		return 1 // CPUID is allowed: it always is
	case archSetCPUID:
		// As Linux on a CPU without CPUID faulting (no cpuid_fault in
		// /proc/cpuinfo): it cannot be made to trap.
		return errno(ENODEV)
	}
	return errno(EINVAL)
}

// alarm returns the seconds that were left of the timer before.
func (t *Thread) alarm(secs uint64) uint64 {
	p := t.P
	p.mu.Lock()
	defer p.mu.Unlock()
	left := alarmSeconds(p.itimerLeftLocked())
	p.armItimerLocked(time.Duration(uint32(secs))*time.Second, 0)
	return left
}

// sysUtimesLegacy implements utime/utimes/futimesat.
func (t *Thread) sysUtimesLegacy(nr, a0, a1, a2 uint64) uint64 {
	dirfd, pathAddr, times := AT_FDCWD, a0, a1
	if nr == SYS_FUTIMESAT {
		dirfd, pathAddr, times = int(int32(a0)), a1, a2
	}
	p, err := t.str(pathAddr)
	if err != nil {
		return errno(err)
	}
	n, err := t.lookupAt(dirfd, p, true, 0)
	if err != nil {
		return errno(err)
	}
	now := time.Now()
	at, mt := now, now
	if times != 0 {
		le := binary.LittleEndian
		if nr == SYS_UTIME { // struct utimbuf { time_t actime, modtime; }
			var b [16]byte
			if err := t.P.MM.CopyIn(times, b[:]); err != nil {
				return errno(EFAULT)
			}
			at = time.Unix(int64(le.Uint64(b[0:])), 0)
			mt = time.Unix(int64(le.Uint64(b[8:])), 0)
		} else { // struct timeval[2]
			var b [32]byte
			if err := t.P.MM.CopyIn(times, b[:]); err != nil {
				return errno(EFAULT)
			}
			at = time.Unix(int64(le.Uint64(b[0:])), int64(le.Uint64(b[8:]))*1000)
			mt = time.Unix(int64(le.Uint64(b[16:])), int64(le.Uint64(b[24:]))*1000)
		}
	}
	if err := t.mayTouch(n, times == 0); err != nil {
		return errno(err)
	}
	n.SetTimes(at, mt)
	return 0
}

// hwcap is AT_HWCAP for programs of this kernel.
func (k *Kernel) hwcap() uint64 { return defaultHWCap }

// auditArch is AUDIT_ARCH_*, as seccomp filters see it.
const auditArch = 0xC000003E

// syscallLen is the length of the instruction that makes a system call.
const syscallLen = 2

// syscallRollback is what the register of the result holds if a system call
// is undone: a call leaves the number in rax.
func syscallRollback(nr uint64, args [6]uint64) uint64 { return nr }

// traceSegv is for arm64 only.
func (t *Thread) traceSegv(addr uint64) {}

// traceAbort is for arm64 only.
func (t *Thread) traceAbort() {}

// backtrace is for arm64 only.
func (t *Thread) backtrace(int) []string { return nil }
