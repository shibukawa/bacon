package kernel

import (
	"encoding/binary"
	"fmt"

	. "github.com/shibukawa/bacon/internal/linux"
)

// Flags of pidfd_open and pidfd_send_signal.
const (
	PIDFD_THREAD = O_EXCL

	PIDFD_SIGNAL_THREAD        = 1
	PIDFD_SIGNAL_THREAD_GROUP  = 2
	PIDFD_SIGNAL_PROCESS_GROUP = 4
)

// pidFD is a descriptor of a process, or with PIDFD_THREAD of one of its
// threads. It becomes readable when that has exited, and hangs up once the
// process is reaped.
type pidFD struct {
	fileBase
	p *Process
	t *Thread // PIDFD_THREAD; nil: the process
}

func (p *pidFD) Queue() *WaitQueue { return &p.p.exitQ }

func (p *pidFD) Readiness(mask uint32) uint32 {
	exited := p.t != nil && p.t.exited.Load()
	select {
	case <-p.p.Done:
		exited = true
	default:
	}
	if !exited {
		return 0
	}
	// POLLHUP once it is reaped, as Linux's pidfd_poll; it is reported
	// whatever was asked for.
	p.p.mu.Lock()
	reaped := p.p.reaped
	p.p.mu.Unlock()
	if reaped {
		return mask&(POLLIN|POLLRDNORM) | POLLHUP
	}
	return mask & (POLLIN | POLLRDNORM)
}

func (p *pidFD) Stat(*File) (Stat, error) {
	return Stat{Dev: 0xD, Ino: uint64(p.p.PID), Mode: S_IFREG | 0o700, Nlink: 1, Blksize: 4096}, nil
}

// fdinfo is what /proc/PID/fdinfo/N has for a pidfd; -1 is a process that is
// gone.
func (p *pidFD) fdinfo() string {
	pid := p.p.PID
	if p.p.k.Process(pid) != p.p {
		pid = -1
	}
	return fmt.Sprintf("Pid:\t%d\nNSpid:\t%d\n", pid, pid)
}

func newPidFile(p *Process, flags int) *File {
	return NewFile(&pidFD{p: p}, nil, O_RDWR|flags&O_NONBLOCK, "anon_inode:[pidfd]")
}

// newThreadPidFile is newPidFile for a thread (PIDFD_THREAD).
func newThreadPidFile(t *Thread, flags int) *File {
	return NewFile(&pidFD{p: t.P, t: t}, nil, O_RDWR|flags&(O_NONBLOCK|PIDFD_THREAD), "anon_inode:[pidfd]")
}

// pidfdProcess returns the process of a pidfd.
func (t *Thread) pidfdProcess(fd int) (*Process, *File, error) {
	pf, f, err := t.pidfd(fd)
	if err != nil {
		return nil, nil, err
	}
	return pf.p, f, nil
}

// pidfd returns the pidFD of descriptor fd.
func (t *Thread) pidfd(fd int) (*pidFD, *File, error) {
	f, err := t.getFile(fd)
	if err != nil {
		return nil, nil, err
	}
	defer f.DecRef()
	if pf, ok := f.Ops.(*pidFD); ok {
		return pf, f, nil
	}
	return nil, nil, EBADF
}

func (t *Thread) sysPidfdOpen(pid, flags int) uint64 {
	if pid <= 0 || flags&^(O_NONBLOCK|PIDFD_THREAD) != 0 {
		return errno(EINVAL)
	}
	if flags&PIDFD_THREAD != 0 {
		th := t.P.k.Thread(pid)
		if th == nil || th.exited.Load() {
			return errno(ESRCH)
		}
		return t.newFD(newThreadPidFile(th, flags), true)
	}
	p := t.P.k.Process(pid)
	if p == nil {
		if t.P.k.Thread(pid) != nil {
			return errno(EINVAL) // not the leader of its process
		}
		return errno(ESRCH)
	}
	return t.newFD(newPidFile(p, flags), true)
}

func (t *Thread) sysPidfdSendSignal(fd, sig int, info uint64, flags int) uint64 {
	if flags&^(PIDFD_SIGNAL_THREAD|PIDFD_SIGNAL_THREAD_GROUP|PIDFD_SIGNAL_PROCESS_GROUP) != 0 || flags&(flags-1) != 0 || sig < 0 || sig > NSIG {
		return errno(EINVAL)
	}
	pf, _, err := t.pidfd(fd)
	if err != nil {
		return errno(err)
	}
	p := pf.p
	// To whom: a thread's pidfd signals the thread unless told otherwise,
	// a process's the process; PIDFD_SIGNAL_THREAD with a process's is for
	// its leader.
	var target *Thread
	switch {
	case flags == PIDFD_SIGNAL_THREAD && pf.t != nil, flags == 0 && pf.t != nil:
		target = pf.t
	case flags == PIDFD_SIGNAL_THREAD:
		target = t.P.k.Thread(p.PID)
	case flags == PIDFD_SIGNAL_PROCESS_GROUP:
		if info != 0 {
			return errno(EINVAL)
		}
		return t.sysKill(-p.PGID, sig)
	}
	si := SigInfo{Signo: sig, Code: SI_USER, PID: int32(t.P.PID), UID: t.P.Creds.UID}
	if info != 0 {
		raw := make([]byte, 128)
		if err := t.P.MM.CopyIn(info, raw); err != nil {
			return errno(EFAULT)
		}
		if int(int32(binary.LittleEndian.Uint32(raw))) != sig {
			return errno(EINVAL)
		}
		code := int32(binary.LittleEndian.Uint32(raw[8:]))
		if p != t.P && (code >= 0 || code == SI_TKILL) {
			return errno(EPERM)
		}
		si = SigInfo{Signo: sig, Code: code, Raw: raw}
	}
	if t.P.k.Process(p.PID) != p {
		return errno(ESRCH)
	}
	if !t.mayKill(p, sig) {
		return errno(EPERM)
	}
	if target != nil {
		if target.exited.Load() {
			return errno(ESRCH)
		}
		if sig != 0 {
			if info == 0 {
				si.Code = SI_TKILL
			}
			target.signalThread(si)
		}
		return 0
	}
	t.killProcess(p, si)
	return 0
}

func (t *Thread) sysPidfdGetfd(fd, target, flags int) uint64 {
	if flags != 0 {
		return errno(EINVAL)
	}
	p, _, err := t.pidfdProcess(fd)
	if err != nil {
		return errno(err)
	}
	if !t.mayTrace(p) {
		return errno(EPERM)
	}
	select {
	case <-p.Done:
		return errno(ESRCH)
	default:
	}
	f, err := p.FDs.Get(target)
	if err != nil {
		return errno(err)
	}
	return t.newFD(f, true)
}

// mayTrace reports whether t may look into p and change it (ptrace, its
// memory and descriptors).
func (t *Thread) mayTrace(p *Process) bool {
	if p == t.P {
		return true
	}
	c, o := t.P.creds(), p.creds()
	return c.mayInspect(&o) && (!p.undumpable.Load() || c.effective.has(capSysPtrace))
}
