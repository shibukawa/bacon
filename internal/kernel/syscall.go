package kernel

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"sync"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vfs"
)

// errno converts an error to a negative syscall return value.
func errno(err error) uint64 {
	if err == nil {
		return 0
	}
	e, ok := err.(Errno)
	if !ok {
		switch err {
		case mm.ErrFault:
			e = EFAULT
		case mm.ErrNoMem:
			e = ENOMEM
		case mm.ErrInval:
			e = EINVAL
		case mm.ErrExist:
			e = EEXIST
		case mm.ErrAcces:
			e = EACCES
		default:
			// A host error with a meaning of its own (the disk full, the
			// host's descriptors used up) is not an I/O error.
			if h, ok := vfs.HostErrno(err).(Errno); ok {
				e = h
			} else {
				e = EIO
			}
		}
	}
	return uint64(-int64(e))
}

func itoa(v int) string { return strconv.Itoa(v) }

// tracePath is the path that a system call takes, quoted for the trace, or "".
func (t *Thread) tracePath(nr, a0, a1, a2 uint64) string {
	var va uint64
	switch nr {
	case SYS_WRITE, SYS_WRITEV: // what is written, as strace shows it
		return " " + strconv.Quote(string(t.traceData(nr, a1, a2)))
	case SYS_MOUNT: // source, target, type
		var out string
		for _, va := range []uint64{a0, a1, a2} {
			s, _ := t.P.MM.CopyInString(va, 4096)
			out += " " + strconv.Quote(s)
		}
		return out
	case SYS_UMOUNT2:
		va = a0
	case SYS_CONNECT, SYS_BIND: // a Unix socket's path
		b := make([]byte, min(a2, 110))
		if len(b) < 3 || t.P.MM.CopyIn(a1, b) != nil || le.Uint16(b) != 1 {
			return ""
		}
		name := b[2:]
		if name[0] == 0 {
			name[0] = '@' // abstract
		}
		if i := bytes.IndexByte(name, 0); i > 0 {
			name = name[:i]
		}
		return " " + strconv.Quote(string(name))
	case SYS_EXECVE:
		va = a0
	case SYS_OPENAT, SYS_NEWFSTATAT, SYS_FACCESSAT, SYS_FACCESSAT2, SYS_READLINKAT, SYS_UNLINKAT, SYS_MKDIRAT, SYS_STATX, SYS_EXECVEAT, SYS_MKNODAT:
		va = a1
	default:
		return ""
	}
	p, err := t.P.MM.CopyInString(va, 4096)
	if err != nil {
		return " <bad path>"
	}
	return " " + strconv.Quote(p)
}

func (t *Thread) syscall(nr, a0, a1, a2, a3, a4, a5 uint64) uint64 {
	k := t.P.k
	var ret uint64
	if k.Trace != nil && nr != SYS_RT_SIGRETURN {
		path := t.tracePath(nr, a0, a1, a2) // before the call: execve replaces the memory
		defer func() {
			if !t.regsSet {
				fmt.Fprintf(k.Trace, "[%d] %s(%#x, %#x, %#x, %#x)%s = %s\n", t.TID, sysName(nr), a0, a1, a2, a3, path, retString(ret))
			} else {
				fmt.Fprintf(k.Trace, "[%d] %s(...)%s -> new context\n", t.TID, sysName(nr), path)
			}
		}()
	}
	if k.Trace != nil && (nr == SYS_FUTEX || nr == SYS_EPOLL_PWAIT || nr == SYS_PPOLL || nr == SYS_WAIT4 || nr == SYS_READ || nr == SYS_NANOSLEEP) {
		fmt.Fprintf(k.Trace, "[%d] %s(%#x, %#x, %#x, %#x) ...\n", t.TID, sysName(nr), a0, a1, a2, a3)
	}
	if t.streamPipe != nil && nr != SYS_WRITE && nr != SYS_WRITEV {
		t.stopStream()
	}
	if s := t.seccomp.Load(); s != nil {
		if r, ok := t.checkSeccomp(s, nr, [6]uint64{a0, a1, a2, a3, a4, a5}); !ok {
			ret = r
			return ret
		}
		a := t.exc.Args
		nr, a0, a1, a2, a3, a4, a5 = t.exc.Nr, a[0], a[1], a[2], a[3], a[4], a[5]
	}
	ret = t.dispatch(nr, a0, a1, a2, a3, a4, a5)
	t.P.countCall(nr, ret)
	return ret
}

func retString(r uint64) string {
	if int64(r) < 0 && int64(r) > -4096 {
		return "-" + Errno(-int64(r)).Error()
	}
	return fmt.Sprintf("%#x", r)
}

func (t *Thread) dispatch(nr, a0, a1, a2, a3, a4, a5 uint64) uint64 {
	p := t.P
	i := func(v uint64) int { return int(int32(v)) }
	switch nr {
	// --- process / thread ---
	case SYS_EXIT:
		t.sysExit(int(a0))
		return 0
	case SYS_EXIT_GROUP:
		t.sysExitGroup(int(a0))
		return 0
	case SYS_GETPID:
		return uint64(p.PID)
	case SYS_GETTID:
		return uint64(t.TID)
	case SYS_GETPPID:
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.parent == nil {
			return 0
		}
		return uint64(p.parent.PID)
	case SYS_SET_TID_ADDRESS:
		t.clearTID = a0
		return uint64(t.TID)
	case SYS_SET_ROBUST_LIST:
		if a1 != 24 { // sizeof(struct robust_list_head)
			return errno(EINVAL)
		}
		t.robust = a0
		return 0
	case SYS_GET_ROBUST_LIST:
		return t.sysGetRobustList(i(a0), a1, a2)
	case SYS_PIDFD_OPEN:
		return t.sysPidfdOpen(i(a0), i(a1))
	case SYS_PIDFD_SEND_SIGNAL:
		return t.sysPidfdSendSignal(i(a0), i(a1), a2, i(a3))
	case SYS_PIDFD_GETFD:
		return t.sysPidfdGetfd(i(a0), i(a1), i(a2))
	case SYS_CLONE:
		return t.archClone(a0, a1, a2, a3, a4)
	case SYS_CLONE3:
		return t.sysClone3(a0, a1)
	case SYS_EXECVE:
		return t.sysExecve(a0, a1, a2)
	case SYS_EXECVEAT:
		return t.sysExecveat(i(a0), a1, a2, a3, i(a4))
	case SYS_WAIT4:
		return t.sysWait4(i(a0), a1, i(a2), a3)
	case SYS_WAITID:
		return t.sysWaitid(i(a0), i(a1), a2, i(a3), a4)
	case SYS_FUTEX:
		return t.sysFutex(a0, i(a1), uint32(a2), a3, a4, uint32(a5))
	case SYS_SCHED_YIELD:
		runtime.Gosched()
		return 0
	case SYS_GETCPU:
		if a0 != 0 {
			p.MM.CopyOut(a0, make([]byte, 4))
		}
		if a1 != 0 {
			p.MM.CopyOut(a1, make([]byte, 4))
		}
		return 0
	case SYS_PTRACE:
		return t.sysPtrace(int64(a0), i(a1), a2, a3)
	case SYS_PRCTL:
		return t.sysPrctl(i(a0), a1, a2, a3, a4)
	case SYS_PERSONALITY:
		p.mu.Lock()
		defer p.mu.Unlock()
		old := p.personality
		if uint32(a0) != 0xFFFFFFFF { // query only
			p.personality = uint32(a0)
		}
		return uint64(old)
	case SYS_RSEQ:
		return errno(ENOSYS)
	case SYS_MEMBARRIER:
		if a0 == 0 { // MEMBARRIER_CMD_QUERY
			return 0
		}
		return 0

	// --- signals ---
	case SYS_RT_SIGACTION:
		return t.sysRtSigaction(i(a0), a1, a2, a3)
	case SYS_RT_SIGPROCMASK:
		return t.sysRtSigprocmask(i(a0), a1, a2, a3)
	case SYS_RT_SIGRETURN:
		return t.sysRtSigreturn()
	case SYS_SIGALTSTACK:
		return t.sysSigaltstack(a0, a1)
	case SYS_RT_SIGSUSPEND:
		return t.sysRtSigsuspend(a0, a1)
	case SYS_RT_SIGPENDING:
		return t.sysRtSigpending(a0)
	case SYS_RT_SIGTIMEDWAIT:
		return t.sysRtSigtimedwait(a0, a1, a2)
	case SYS_KILL:
		return t.sysKill(i(a0), i(a1))
	case SYS_TKILL:
		return t.sysTgkill(-1, i(a0), i(a1))
	case SYS_TGKILL:
		return t.sysTgkill(i(a0), i(a1), i(a2))
	case SYS_RT_SIGQUEUEINFO, SYS_RT_TGSIGQUEUEINFO:
		k := p.k
		pid := i(a0)
		if nr == SYS_RT_TGSIGQUEUEINFO && a2 == SIGABRT && pid == p.PID {
			t.traceAbort() // bionic's abort
		}
		sig := i(a1)
		info := a2
		if nr == SYS_RT_TGSIGQUEUEINFO {
			sig, info = i(a2), a3
		}
		raw := make([]byte, 128)
		if err := p.MM.CopyIn(info, raw); err != nil {
			return errno(EFAULT)
		}
		if sig < 0 || sig > NSIG {
			return errno(EINVAL)
		}
		si := SigInfo{Signo: sig, Raw: raw}
		if nr == SYS_RT_TGSIGQUEUEINFO {
			th := k.Thread(i(a1))
			if th == nil {
				return errno(ESRCH)
			}
			if !t.mayKill(th.P, sig) {
				return errno(EPERM)
			}
			if sig != 0 {
				th.signalThread(si)
			}
			return 0
		}
		target := k.Process(pid)
		if target == nil {
			return errno(ESRCH)
		}
		if !t.mayKill(target, sig) {
			return errno(EPERM)
		}
		if sig != 0 {
			target.signal(si)
		}
		return 0

	// --- memory ---
	case SYS_BRK:
		up := func(x uint64) uint64 { return (x + mm.PageSize - 1) &^ (mm.PageSize - 1) }
		old := up(p.MM.Brk(0))
		nb := p.MM.Brk(a0)
		if end := up(nb); end > old {
			p.MM.Prefault(old, min(end-old, mm.PrefaultMax))
		}
		return nb
	case SYS_MMAP:
		return t.sysMmap(a0, a1, i(a2), i(a3), i(a4), a5)
	case SYS_MUNMAP:
		return errno(p.MM.Munmap(a0, a1))
	case SYS_MPROTECT:
		return errno(p.MM.Mprotect(a0, a1, i(a2)))
	case SYS_MREMAP:
		return t.sysMremap(a0, a1, a2, i(a3), a4)
	case SYS_MADVISE:
		return t.sysMadvise(a0, a1, i(a2))
	case SYS_MSYNC:
		const MS_ASYNC, MS_INVALIDATE, MS_SYNC = 1, 2, 4
		if a2&^(MS_ASYNC|MS_INVALIDATE|MS_SYNC) != 0 || a2&(MS_ASYNC|MS_SYNC) == MS_ASYNC|MS_SYNC || a0&4095 != 0 {
			return errno(EINVAL)
		}
		if r := t.mappedRange(a0, a1); r != 0 {
			return r
		}
		if err := p.MM.Sync(a0, a1, a2&MS_SYNC != 0); err != nil {
			return errno(EIO)
		}
		return 0
	case SYS_MLOCK, SYS_MUNLOCK: // no page is ever swapped out
		return t.mappedRange(a0&^4095, a1+a0&4095)
	case SYS_FADVISE64:
		return t.sysFadvise(i(a0), int64(a2), i(a3))
	case SYS_MINCORE:
		// Every page is reported resident. The vector is written a piece at
		// a time: its length comes from the guest.
		if a0&4095 != 0 {
			return errno(EINVAL)
		}
		if a0+a1 > mm.UserTop || a0+a1 < a0 {
			return errno(ENOMEM)
		}
		var ones [4096]byte
		for j := range ones {
			ones[j] = 1
		}
		for n, at := (a1+4095)/4096, a2; n > 0; {
			k := min(n, uint64(len(ones)))
			if err := p.MM.CopyOut(at, ones[:k]); err != nil {
				return errno(EFAULT)
			}
			n, at = n-k, at+k
		}
		return 0

	// --- time ---
	case SYS_CLOCK_GETTIME:
		return t.sysClockGettime(i(a0), a1)
	case SYS_CLOCK_GETRES:
		switch c := i(a0); {
		case c >= 0 && c <= 11 && c != 2 && c != 3 && c != 10: // 10 was CLOCK_SGI_CYCLE
		default:
			if _, ok, err := t.cpuClockOf(c); !ok || err != nil {
				return errno(EINVAL)
			}
		}
		if a1 != 0 {
			var b [16]byte
			binary.LittleEndian.PutUint64(b[8:], 1)
			return errno(p.MM.CopyOut(a1, b[:]))
		}
		return 0
	case SYS_GETTIMEOFDAY:
		if a0 != 0 {
			now := t.P.k.realNow()
			var b [16]byte
			binary.LittleEndian.PutUint64(b[0:], uint64(now/time.Second))
			binary.LittleEndian.PutUint64(b[8:], uint64(now%time.Second/time.Microsecond))
			if err := p.MM.CopyOut(a0, b[:]); err != nil {
				return errno(err)
			}
		}
		if a1 != 0 { // struct timezone: UTC
			return errno(p.MM.CopyOut(a1, make([]byte, 8)))
		}
		return 0
	case SYS_NANOSLEEP:
		return t.sysNanosleep(a0, a1)
	case SYS_CLOCK_NANOSLEEP:
		return t.sysClockNanosleep(i(a0), i(a1), a2, a3)
	case SYS_TIMES:
		if a0 != 0 {
			b := make([]byte, 32)
			self, kids := p.cpuTimes(), p.childTimes()
			for n, d := range []time.Duration{self.user, self.sys, kids.user, kids.sys} {
				binary.LittleEndian.PutUint64(b[8*n:], ticks(d))
			}
			if err := p.MM.CopyOut(a0, b); err != nil {
				return errno(err)
			}
		}
		return uint64(t.P.k.monoNow() / 1e7)
	case SYS_SETITIMER:
		return t.sysSetitimer(i(a0), a1, a2)
	case SYS_GETITIMER:
		return t.sysGetitimer(i(a0), a1)

	// --- credentials ---
	case SYS_GETUID:
		return uint64(p.Creds.UID)
	case SYS_GETEUID:
		return uint64(p.Creds.EUID)
	case SYS_GETGID:
		return uint64(p.Creds.GID)
	case SYS_GETEGID:
		return uint64(p.Creds.EGID)
	case SYS_GETRESUID, SYS_GETRESGID:
		c := p.Creds
		vals := [3]uint32{c.UID, c.EUID, c.SUID}
		if nr == SYS_GETRESGID {
			vals = [3]uint32{c.GID, c.EGID, c.SGID}
		}
		for j, a := range []uint64{a0, a1, a2} {
			var b [4]byte
			binary.LittleEndian.PutUint32(b[:], vals[j])
			if err := p.MM.CopyOut(a, b[:]); err != nil {
				return errno(EFAULT)
			}
		}
		return 0
	case SYS_SETUID, SYS_SETGID, SYS_SETREUID, SYS_SETREGID, SYS_SETRESUID, SYS_SETRESGID, SYS_SETFSUID, SYS_SETFSGID:
		return t.sysSetid(nr, a0, a1, a2)
	case SYS_GETGROUPS:
		g := p.Creds.Groups
		if int32(a0) < 0 {
			return errno(EINVAL)
		}
		if a0 == 0 {
			return uint64(len(g))
		}
		if int(a0) < len(g) {
			return errno(EINVAL)
		}
		b := make([]byte, 4*len(g))
		for j, v := range g {
			binary.LittleEndian.PutUint32(b[4*j:], v)
		}
		if len(b) > 0 {
			if err := p.MM.CopyOut(a1, b); err != nil {
				return errno(EFAULT)
			}
		}
		return uint64(len(g))
	case SYS_SETGROUPS:
		return t.sysSetgroups(a0, a1)
	case SYS_CAPGET:
		return t.sysCapget(a0, a1)
	case SYS_CAPSET:
		return t.sysCapset(a0, a1)

	// --- sessions ---
	case SYS_SETPGID:
		return t.sysSetpgid(i(a0), i(a1))
	case SYS_GETPGID:
		pid := i(a0)
		q := p
		if pid != 0 {
			q = p.k.Process(pid)
			if q == nil {
				return errno(ESRCH)
			}
		}
		return uint64(q.PGID)
	case SYS_GETSID:
		pid := i(a0)
		q := p
		if pid != 0 {
			q = p.k.Process(pid)
			if q == nil {
				return errno(ESRCH)
			}
		}
		return uint64(q.SID)
	case SYS_SETSID:
		if p.PGID == p.PID {
			return errno(EPERM)
		}
		p.SID, p.PGID = p.PID, p.PID
		p.ctty.Store(nil)
		return uint64(p.SID)

	// --- system info ---
	case SYS_UNAME:
		return t.sysUname(a0)
	case SYS_SETHOSTNAME:
		if a1 > 64 { // __NEW_UTS_LEN
			return errno(EINVAL)
		}
		s := make([]byte, a1)
		if err := p.MM.CopyIn(a0, s); err != nil {
			return errno(EFAULT)
		}
		p.k.Hostname = string(s)
		return 0
	case SYS_SYSINFO:
		return t.sysSysinfo(a0)
	case SYS_GETRANDOM:
		n := a1
		if n > 1<<20 {
			n = 1 << 20
		}
		b := make([]byte, n)
		rand.Read(b)
		if err := p.MM.CopyOut(a0, b); err != nil {
			return errno(EFAULT)
		}
		return n
	case SYS_GETRLIMIT:
		return t.sysPrlimit(0, i(a0), 0, a1)
	case SYS_SETRLIMIT:
		return t.sysPrlimit(0, i(a0), a1, 0)
	case SYS_PRLIMIT64:
		return t.sysPrlimit(i(a0), i(a1), a2, a3)
	case SYS_GETRUSAGE:
		var b []byte
		switch int32(a0) {
		case 0: // RUSAGE_SELF
			b = rusageBytes(p.cpuTimes(), p.faults.Load(), p.MM.PeakRSS())
		case 1: // RUSAGE_THREAD
			b = rusageBytes(t.cpu.read(), p.faults.Load(), p.MM.PeakRSS())
		case -1: // RUSAGE_CHILDREN
			b = rusageBytes(p.childTimes(), 0, 0)
		default:
			return errno(EINVAL)
		}
		return errno(p.MM.CopyOut(a1, b))
	case SYS_UMASK:
		p.FS.mu.Lock()
		old := p.FS.Umask
		p.FS.Umask = uint32(a0) & 0o777
		p.FS.mu.Unlock()
		return uint64(old)
	case SYS_SECCOMP:
		return t.sysSeccomp(i(a0), i(a1), a2)
	case SYS_UNSHARE:
		// Android's init and zygote ask for mount namespaces of their own;
		// there is one, which they then share.
		const CLONE_FS, CLONE_FILES, CLONE_NEWNS, CLONE_SYSVSEM = 0x200, 0x400, 0x20000, 0x40000
		if a0 == CLONE_FILES {
			t.unshareFiles()
			return 0
		}
		if p.k.Android && a0&^(CLONE_FS|CLONE_FILES|CLONE_NEWNS|CLONE_SYSVSEM) == 0 && t.capable(capSysAdmin) {
			if a0&CLONE_FILES != 0 {
				t.unshareFiles()
			}
			if a0&CLONE_NEWNS != 0 && p.PID == 1 && p.mounts.Load() == nil {
				// init's: the bootstrap namespace and the default one
				// (that it is in now), which share their mounts but under
				// /apex and /linkerconfig (localMounts). Android 16 and
				// later's init starts its first services in the one,
				// with the bootstrap APEXes and linker configuration, and
				// the rest in the other, with all.
				boot, def := vfs.NewMounts(), vfs.NewMounts()
				boot.Shared, def.Shared = true, true
				p.k.ns.mu.Lock()
				p.k.ns.boot, p.k.ns.def = boot, def
				p.k.ns.mu.Unlock()
				p.mounts.Store(def)
			} else if a0&CLONE_NEWNS != 0 && p.PID != 1 {
				// Zygote's children: a namespace of their own, for what
				// they mount over /data/data, /data/user and /storage
				// for the app alone.
				ms := vfs.NewMounts()
				if old := p.mounts.Load(); old != nil {
					ms = old.Fork()
				}
				p.mounts.Store(ms)
			}
			return 0
		}
		p.k.Unsupported("unshare")
		return errno(EPERM)
	case SYS_SETNS:
		return t.setns(i(a0), a1)
	case SYS_IO_URING_SETUP:
		return errno(ENOSYS)
	case SYS_RESTART_SYSCALL:
		return errno(EINTR)
	}
	if r, ok := t.aioSyscall(nr, a0, a1, a2, a3, a4, a5); ok {
		return r
	}
	if r, ok := t.timerSyscall(nr, a0, a1, a2, a3); ok {
		return r
	}
	if r, ok := t.ipcSyscall(nr, a0, a1, a2, a3, a4); ok {
		return r
	}
	if r, ok := t.schedSyscall(nr, a0, a1, a2, a3); ok {
		return r
	}
	if r, ok := t.miscSyscall(nr, a0, a1, a2, a3, a4, a5); ok {
		return r
	}
	if r, ok := t.fsSyscall(nr, a0, a1, a2, a3, a4, a5); ok {
		return r
	}
	if r, ok := t.netSyscall(nr, a0, a1, a2, a3, a4, a5); ok {
		return r
	}
	if r, ok := t.archSyscall(nr, a0, a1, a2, a3, a4, a5); ok {
		return r
	}
	p.k.Unsupported("syscall " + sysName(nr))
	return errno(ENOSYS)
}

// slack is the timer slack of t (PR_GET_TIMERSLACK).
func (t *Thread) slack() uint64 {
	if v := t.timerSlack.Load(); v != 0 {
		return v
	}
	if v := t.defaultSlack.Load(); v != 0 {
		return v
	}
	return 50000
}

func (t *Thread) sysPrctl(op int, a1, a2, a3, a4 uint64) uint64 {
	p := t.P
	const (
		PR_SET_PDEATHSIG        = 1
		PR_GET_PDEATHSIG        = 2
		PR_GET_DUMPABLE         = 3
		PR_SET_DUMPABLE         = 4
		PR_SET_NAME             = 15
		PR_GET_NAME             = 16
		PR_GET_SECCOMP          = 21
		PR_SET_SECCOMP          = 22
		PR_SET_TIMERSLACK       = 29
		PR_GET_TIMERSLACK       = 30
		PR_SET_CHILD_SUBREAPER  = 36
		PR_GET_CHILD_SUBREAPER  = 37
		PR_SET_VMA              = 0x53564d41
		PR_SET_TAGGED_ADDR_CTRL = 55
		PR_GET_TAGGED_ADDR_CTRL = 56
	)
	switch op {
	case PR_SET_NAME:
		s, err := p.MM.CopyInString(a1, 16)
		if err != nil {
			b := make([]byte, 16)
			p.MM.CopyIn(a1, b)
			s = cstring(b)
		}
		if len(s) > 15 {
			s = s[:15]
		}
		p.mu.Lock()
		if t.TID == p.PID {
			p.Comm = s
		} else {
			t.name = s
		}
		p.mu.Unlock()
		return 0
	case PR_GET_NAME:
		b := make([]byte, 16)
		copy(b, t.comm())
		return errno(p.MM.CopyOut(a1, b))
	case PR_SET_VMA:
		return 0
	case PR_SET_PDEATHSIG:
		if a1 > NSIG {
			return errno(EINVAL)
		}
		p.deathSig.Store(int32(a1))
		return 0
	case PR_GET_PDEATHSIG:
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(p.deathSig.Load()))
		return errno(p.MM.CopyOut(a1, b[:]))
	case PR_SET_DUMPABLE:
		if a1 > 1 {
			return errno(EINVAL)
		}
		p.undumpable.Store(a1 == 0)
		return 0
	case PR_GET_DUMPABLE:
		if p.undumpable.Load() {
			return 0
		}
		return 1
	case PR_SET_TIMERSLACK:
		if a1 == 0 {
			a1 = t.defaultSlack.Load()
		}
		t.timerSlack.Store(a1)
		return 0
	case PR_GET_TIMERSLACK:
		return t.slack()
	case PR_SET_CHILD_SUBREAPER:
		p.mu.Lock()
		p.subreaper = a1 != 0
		p.mu.Unlock()
		return 0
	case PR_GET_CHILD_SUBREAPER:
		var b [4]byte
		p.mu.Lock()
		if p.subreaper {
			b[0] = 1
		}
		p.mu.Unlock()
		return errno(p.MM.CopyOut(a1, b[:]))
	case PR_GET_SECCOMP:
		return uint64(t.seccomp.Load().mode())
	case PR_SET_SECCOMP:
		switch a1 {
		case seccompModeStrict:
			return t.setSeccompStrict()
		case seccompModeFilter:
			return t.sysSeccomp(1, 0, a2)
		}
		return errno(EINVAL)
	case PR_SET_TAGGED_ADDR_CTRL, PR_GET_TAGGED_ADDR_CTRL:
		// arm64 only. bacon always takes tagged pointers (mm.Untag), so
		// enabling them succeeds and they are on; MTE (the other bits)
		// is not there.
		const PR_TAGGED_ADDR_ENABLE = 1
		switch {
		case runtime.GOARCH != "arm64":
			return errno(EINVAL)
		case op == PR_GET_TAGGED_ADDR_CTRL && a1|a2|a3|a4 == 0:
			return PR_TAGGED_ADDR_ENABLE
		case op == PR_SET_TAGGED_ADDR_CTRL && a1&^PR_TAGGED_ADDR_ENABLE == 0 && a2|a3|a4 == 0:
			return 0
		}
		return errno(EINVAL)
	}
	p.mu.Lock()
	ret, ok := p.Creds.prctl(op, a1, a2, a3, a4)
	p.mu.Unlock()
	if ok {
		return ret
	}
	p.k.Unsupported("prctl " + itoa(op))
	return errno(EINVAL)
}

func (t *Thread) sysMmap(addr, length uint64, prot, flags, fd int, off uint64) uint64 {
	p := t.P
	if off&4095 != 0 || length == 0 {
		return errno(EINVAL)
	}
	typ := flags & mm.MAP_SHARED_VALIDATE
	if typ == 0 {
		return errno(EINVAL)
	}
	if mmapArchFlags&mm.MAP_32BIT == 0 {
		flags &^= mm.MAP_32BIT
	}
	name := ""
	var backing mm.Backing
	var shared *mm.SharedObject
	var unused func() // forgets a file's shared object that nothing maps
	if flags&mm.MAP_ANONYMOUS == 0 {
		f, err := t.getIOFile(fd)
		if err != nil {
			return errno(err)
		}
		defer f.DecRef()
		if f.Inode == nil || f.Inode.Data == nil {
			if dev, ok := f.Ops.(mappable); ok {
				obj, start, err := dev.Mmap(off, length)
				if err != nil {
					return errno(err)
				}
				shared, off = obj, start
			} else {
				return errno(ENODEV)
			}
		} else {
			if !f.Readable() {
				return errno(EACCES)
			}
			if typ != mm.MAP_PRIVATE && prot&mm.PROT_WRITE != 0 && !f.Writable() {
				return errno(EACCES)
			}
			if typ != mm.MAP_PRIVATE && f.Inode.Seals.Load()&(F_SEAL_WRITE|F_SEAL_FUTURE_WRITE) != 0 {
				if prot&mm.PROT_WRITE != 0 {
					return errno(EPERM)
				}
				flags |= mm.MapNoMayWrite
			}
			name = f.Path
			f.Inode.SetMapped()
			if ff, ok := f.Ops.(*fuseFile); ok {
				snap, err := t.fuseMmap(ff, typ, prot, off, length)
				if err != nil {
					return errno(err)
				}
				if typ == mm.MAP_PRIVATE {
					backing = snap
				} else {
					shared = mm.NewSharedObject(p.k.M.Mem, snap)
					defer shared.Release() // the mapping keeps it
				}
			} else if typ == mm.MAP_PRIVATE {
				backing = inodeReader{p.k, f.Inode}
			} else {
				shared = p.k.sharedObjectFor(f)
				ino, o := f.Inode, shared
				unused = func() { p.k.sharedIdle(ino, o) }
				off = 0 + off
			}
		}
	} else if typ != mm.MAP_PRIVATE {
		shared = mm.NewSharedObject(p.k.M.Mem, nil)
		defer shared.Release() // the mapping keeps it
		off = 0
	}
	if flags&mm.MAP_STACK != 0 {
		name = "[stack]"
	}
	a, err := p.MM.Mmap(addr, length, prot, flags, backing, off, shared, name)
	if err != nil {
		if unused != nil {
			unused()
		}
		return errno(err)
	}
	if backing == nil && shared == nil {
		p.MM.Prefault(a, length)
	}
	return a
}

func (t *Thread) sysMremap(old, oldSize, newSize uint64, flags int, newAddr uint64) uint64 {
	const (
		MREMAP_MAYMOVE = 1
		MREMAP_FIXED   = 2
	)
	p := t.P
	if old&4095 != 0 || newSize == 0 {
		return errno(EINVAL)
	}
	oldSize = (oldSize + 4095) &^ 4095
	newSize = (newSize + 4095) &^ 4095
	p.MM.MergeRange(old, old+oldSize)
	v, ok := p.MM.FindVMA(old)
	if !ok {
		return errno(EFAULT)
	}
	if newSize <= oldSize && flags&MREMAP_FIXED == 0 {
		if newSize < oldSize {
			p.MM.Munmap(old+newSize, oldSize-newSize)
		}
		return old
	}
	// Try to grow in place.
	if flags&MREMAP_FIXED == 0 && v.End == old+oldSize {
		if _, err := p.MM.Mmap(old+oldSize, newSize-oldSize, v.Prot, mm.MAP_PRIVATE|mm.MAP_ANONYMOUS|mm.MAP_FIXED_NOREPLACE, nil, 0, nil, v.Name); err == nil {
			p.MM.MergeAdjacent(old)
			return old
		}
	}
	if flags&MREMAP_MAYMOVE == 0 {
		return errno(ENOMEM)
	}
	mflags := mm.MAP_PRIVATE | mm.MAP_ANONYMOUS
	if flags&MREMAP_FIXED != 0 {
		mflags |= mm.MAP_FIXED
	}
	na, err := p.MM.Mremap(old, oldSize, newSize, newAddr, mflags)
	if err != nil {
		return errno(err)
	}
	return na
}

// mappedRange checks a range of memory that a call works on (whole pages
// from addr): 0, or ENOMEM where some of it is not mapped or it wraps.
func (t *Thread) mappedRange(addr, length uint64) uint64 {
	end := addr + (length+4095)&^4095
	if end < addr || length > 1<<63 {
		return errno(ENOMEM)
	}
	for va := addr; va < end; {
		v, ok := t.P.MM.FindVMA(va)
		if !ok {
			return errno(ENOMEM)
		}
		va = v.End
	}
	return 0
}

func (t *Thread) sysFadvise(fd int, length int64, advice int) uint64 {
	f, err := t.getFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if st, _ := f.Ops.Stat(f); st.Mode&S_IFMT == S_IFIFO {
		return errno(ESPIPE)
	}
	if advice < 0 || advice > 5 || length < 0 { // POSIX_FADV_NORMAL .. POSIX_FADV_NOREUSE
		return errno(EINVAL)
	}
	return 0 // advice only: the host's page cache does the rest
}

// validMadvise are the values of advice that Linux 6.12 knows.
func validMadvise(advice int) bool {
	switch {
	case advice >= 0 && advice <= 4, advice >= 8 && advice <= 25, advice >= 100 && advice <= 103:
		return true
	}
	return false
}

func (t *Thread) sysMadvise(addr, length uint64, advice int) uint64 {
	const MADV_DONTNEED = 4
	const MADV_FREE = 8
	if addr&4095 != 0 || !validMadvise(advice) || addr+length < addr {
		return errno(EINVAL)
	}
	if length == 0 {
		return 0
	}
	// As Linux, the parts that are mapped take the advice and a hole
	// fails it with ENOMEM.
	r := t.mappedRange(addr, length)
	switch advice {
	case MADV_DONTNEED:
		t.P.MM.DiscardPages(addr, length)
	case MADV_FREE:
		// Allocators (jemalloc, mimalloc) give memory back with it. The
		// pages could stay until memory is short, but nothing here asks
		// for them back then: they go now.
		t.P.MM.FreeAnon(addr, length)
	}
	return r
}

func (t *Thread) sysClockGettime(clock int, ts uint64) uint64 {
	var d time.Duration
	switch clock {
	case 0, 5, 8, 11: // REALTIME, REALTIME_COARSE, REALTIME_ALARM, TAI
		d = t.P.k.realNow()
	case 1, 4, 6, 7, 9: // MONOTONIC, RAW, COARSE, BOOTTIME, BOOTTIME_ALARM
		d = t.P.k.monoNow()
	default:
		a, ok, err := t.cpuClockOf(clock)
		if !ok || err != nil {
			return errno(EINVAL)
		}
		d = a.now()
	}
	var b [16]byte
	binary.LittleEndian.PutUint64(b[0:], uint64(d/time.Second))
	binary.LittleEndian.PutUint64(b[8:], uint64(d%time.Second))
	return errno(t.P.MM.CopyOut(ts, b[:]))
}

// ticks converts to clock ticks (USER_HZ, 100 per second).
func ticks(d time.Duration) uint64 { return uint64(max(d, 0) / (10 * time.Millisecond)) }

// rusageBytes encodes a struct rusage. peak is in pages.
func rusageBytes(cpu cpuTimes, faults uint64, peak int) []byte {
	b := make([]byte, 144)
	for i, v := range []uint64{
		uint64(cpu.user / time.Second), uint64(cpu.user % time.Second / time.Microsecond),
		uint64(cpu.sys / time.Second), uint64(cpu.sys % time.Second / time.Microsecond),
		uint64(peak) * 4, // ru_maxrss, kB
		0, 0, 0,
		faults, // ru_minflt
	} {
		binary.LittleEndian.PutUint64(b[8*i:], v)
	}
	return b
}

func (t *Thread) sleep(d time.Duration, rem uint64) uint64 {
	dl := t.waitUntil(d)
	err := t.Block(nil, dl.remaining())
	for err == nil { // spurious wake
		err = t.Block(nil, dl.remaining())
	}
	if err == EINTR {
		if rem != 0 {
			left := dl.remaining()
			var b [16]byte
			binary.LittleEndian.PutUint64(b[0:], uint64(left/time.Second))
			binary.LittleEndian.PutUint64(b[8:], uint64(left%time.Second))
			if t.P.MM.CopyOut(rem, b[:]) != nil {
				return errno(EFAULT)
			}
		}
		return errno(ERESTARTNOHAND)
	}
	return 0
}

func (t *Thread) sysNanosleep(req, rem uint64) uint64 {
	d, err := t.readTimeout(req)
	if err != nil {
		return errno(err)
	}
	return t.sleep(d, rem)
}

func (t *Thread) sysClockNanosleep(clock, flags int, req, rem uint64) uint64 {
	switch clock {
	case 3, 4, 5, 6: // THREAD_CPUTIME_ID, MONOTONIC_RAW and the COARSE ones
		return errno(EOPNOTSUPP) // clocks that Linux cannot sleep on
	}
	d, err := t.readTimeout(req)
	if err != nil {
		return errno(err)
	}
	if a, ok, err := t.cpuClockOf(clock); err != nil {
		return errno(err)
	} else if ok {
		return t.sleepCPU(a, flags&1 != 0, d, rem)
	}
	if flags&1 != 0 { // TIMER_ABSTIME
		now := t.P.k.clockNow(clock)
		d -= now
		if d < 0 {
			d = 0
		}
		rem = 0
	}
	return t.sleep(d, rem)
}

// armItimerLocked (re)starts ITIMER_REAL: SIGALRM after value, then every
// interval (if not 0). value 0 disarms it. Called with p.mu held.
func (p *Process) armItimerLocked(value, interval time.Duration) {
	if p.itimer != nil {
		p.itimer.Stop()
		p.itimer = nil
	}
	p.itimerGen++
	p.itimerIval = interval
	if value <= 0 {
		return
	}
	gen := p.itimerGen
	p.itimerNext = monotonicAfter(value)
	var fire func()
	fire = func() {
		p.mu.Lock()
		if p.itimerGen != gen {
			p.mu.Unlock()
			return // re-armed meanwhile
		}
		if left := p.itimerNext - monotonicNow(); left > 0 { // see Thread.Block
			p.itimer.Reset(left)
			p.mu.Unlock()
			return
		}
		if interval > 0 {
			p.itimerNext = monotonicAfter(interval)
			p.itimer = time.AfterFunc(interval, fire)
		} else {
			p.itimer = nil
		}
		p.mu.Unlock()
		p.signal(SigInfo{Signo: SIGALRM, Code: SI_KERNEL})
	}
	p.itimer = time.AfterFunc(value, fire)
}

func (t *Thread) sysSetpgid(pid, pgid int) uint64 {
	p := t.P
	q := p
	if pid != 0 && pid != p.PID {
		q = p.k.Process(pid)
		if q == nil {
			return errno(ESRCH)
		}
	}
	if pgid == 0 {
		pgid = q.PID
	}
	q.PGID = pgid
	return 0
}

func (t *Thread) sysUname(addr uint64) uint64 {
	b := make([]byte, 65*6)
	put := func(i int, s string) { copy(b[65*i:65*i+64], s) }
	put(0, "Linux")
	put(1, t.P.k.Hostname)
	put(2, t.P.k.release())
	put(3, "#1 SMP PREEMPT_DYNAMIC")
	put(4, unameMachine)
	put(5, "(none)")
	return errno(t.P.MM.CopyOut(addr, b))
}

func (t *Thread) sysSysinfo(addr uint64) uint64 {
	b := make([]byte, 112)
	le := binary.LittleEndian
	le.PutUint64(b[0:], uint64(t.P.k.monoNow()/time.Second))
	for i, l := range t.P.k.loadAvg() {
		le.PutUint64(b[8+8*i:], uint64(l*65536)) // SI_LOAD_SHIFT
	}
	mem := t.P.k.M.Mem
	le.PutUint64(b[32:], mem.Size)
	le.PutUint64(b[40:], mem.Size-uint64(mem.Used())*4096)
	t.P.k.mu.Lock()
	le.PutUint16(b[80:], uint16(len(t.P.k.procs)))
	t.P.k.mu.Unlock()
	le.PutUint32(b[104:], 1)
	return errno(t.P.MM.CopyOut(addr, b))
}

const rlimInfinity = ^uint64(0)

func defaultRlimit(res int) [2]uint64 {
	switch res {
	case 3: // RLIMIT_STACK
		return [2]uint64{8 << 20, rlimInfinity}
	case 7: // RLIMIT_NOFILE
		return [2]uint64{1048576, 1048576}
	case 4: // RLIMIT_CORE
		return [2]uint64{0, rlimInfinity}
	case 8: // MEMLOCK
		return [2]uint64{8 << 20, 8 << 20}
	case 11: // RLIMIT_SIGPENDING
		return [2]uint64{63508, 63508}
	case 12: // RLIMIT_MSGQUEUE
		return [2]uint64{819200, 819200}
	case 13, 14: // RLIMIT_NICE, RLIMIT_RTPRIO
		return [2]uint64{0, 0}
	}
	return [2]uint64{rlimInfinity, rlimInfinity}
}

func (p *Process) rlimit(res int) [2]uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if v, ok := p.rlimits[res]; ok {
		return v
	}
	return defaultRlimit(res)
}

func (t *Thread) sysPrlimit(pid, res int, newp, oldp uint64) uint64 {
	p := t.P
	if pid != 0 && pid != p.PID {
		if p = p.k.Process(pid); p == nil {
			return errno(ESRCH)
		}
	}
	if res < 0 || res >= 16 {
		return errno(EINVAL)
	}
	if oldp != 0 {
		v := p.rlimit(res)
		var b [16]byte
		binary.LittleEndian.PutUint64(b[0:], v[0])
		binary.LittleEndian.PutUint64(b[8:], v[1])
		if err := t.P.MM.CopyOut(oldp, b[:]); err != nil {
			return errno(EFAULT)
		}
	}
	if newp != 0 {
		var b [16]byte
		if err := t.P.MM.CopyIn(newp, b[:]); err != nil {
			return errno(EFAULT)
		}
		p.mu.Lock()
		p.rlimits[res] = [2]uint64{binary.LittleEndian.Uint64(b[0:]), binary.LittleEndian.Uint64(b[8:])}
		p.mu.Unlock()
		if res == 0 { // RLIMIT_CPU
			p.limitCPU()
		}
	}
	return 0
}

func (p *Process) fdLimit() int {
	v := p.rlimit(7)[0]
	if v > 1<<20 {
		return 1 << 20
	}
	return int(v)
}

// traceData is the start of what write or writev (iovecs at va, n of them)
// write: 256 bytes, or $BACON_TRACE_DATA.
func (t *Thread) traceData(nr, va, n uint64) []byte {
	most := traceDataSize()
	if nr == SYS_WRITE {
		b := make([]byte, min(n, uint64(most)))
		if t.P.MM.CopyIn(va, b) != nil {
			return nil
		}
		return b
	}
	var out []byte
	for i := uint64(0); i < min(n, 16) && len(out) < most; i++ {
		iov := make([]byte, 16)
		if t.P.MM.CopyIn(va+16*i, iov) != nil {
			break
		}
		base, l := le.Uint64(iov), le.Uint64(iov[8:])
		b := make([]byte, min(l, uint64(most-len(out))))
		if t.P.MM.CopyIn(base, b) != nil {
			break
		}
		out = append(out, b...)
	}
	return out
}

var traceDataSize = sync.OnceValue(func() int {
	if n, err := strconv.Atoi(os.Getenv("BACON_TRACE_DATA")); err == nil && n > 0 {
		return n
	}
	return 256
})
