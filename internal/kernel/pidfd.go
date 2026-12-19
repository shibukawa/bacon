package kernel

import (
	"encoding/binary"
	"fmt"

	. "github.com/shibukawa/bacon/internal/linux"
)

// pidFD is a descriptor of a process. It becomes readable when the process
// has exited.
type pidFD struct {
	fileBase
	p *Process
}

func (p *pidFD) Queue() *WaitQueue { return &p.p.exitQ }

func (p *pidFD) Readiness(mask uint32) uint32 {
	select {
	case <-p.p.Done:
		return mask & (POLLIN | POLLRDNORM)
	default:
		return 0
	}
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

// pidfdProcess returns the process of a pidfd.
func (t *Thread) pidfdProcess(fd int) (*Process, *File, error) {
	f, err := t.getFile(fd)
	if err != nil {
		return nil, nil, err
	}
	defer f.DecRef()
	if pf, ok := f.Ops.(*pidFD); ok {
		return pf.p, f, nil
	}
	return nil, nil, EBADF
}

func (t *Thread) sysPidfdOpen(pid, flags int) uint64 {
	if pid <= 0 || flags&^O_NONBLOCK != 0 {
		return errno(EINVAL)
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
	if flags != 0 || sig < 0 || sig > NSIG {
		return errno(EINVAL)
	}
	p, _, err := t.pidfdProcess(fd)
	if err != nil {
		return errno(err)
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
