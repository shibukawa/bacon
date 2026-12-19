package kernel

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"path"
	"strings"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/loader"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/pcache"
	"github.com/shibukawa/bacon/internal/vfs"
	"github.com/shibukawa/bacon/internal/vm"
	"github.com/shibukawa/bacon/internal/winevent"
)

// inodeReader reads a file for mappings. It goes through the inode because a
// write can replace its data (copy-up).
type inodeReader struct {
	k   *Kernel
	ino *vfs.Inode
}

// CacheID allows sharing read-only pages. Files on bind mounts can change on
// the host without bacon noticing, so their pages are not kept.
func (r inodeReader) CacheID() uint64 {
	if r.ino.Host != "" {
		return 0
	}
	return r.ino.Ino
}

// PageKey offers pages of unmodified image files to the cross-container
// page cache. Their data is a range of the immutable layer tar.
func (r inodeReader) PageKey(off int64) (pcache.Key, func([]byte), bool) {
	if r.ino.Host != "" {
		return pcache.Key{}, nil, false
	}
	b, ok := r.ino.Contents().(*vfs.BlobData)
	if !ok || b.Layer == 0 || off < 0 || off >= b.N {
		return pcache.Key{}, nil, false
	}
	n := min(b.N-off, pcache.PageSize)
	k := pcache.Key{Layer: b.Layer, Off: uint64(b.Off + off), N: uint32(n)}
	return k, func(p []byte) { b.R.ReadAt(p[:n], b.Off+off) }, true
}

func (r inodeReader) ReadAt(p []byte, off int64) (int, error) {
	if o := r.k.sharedObject(r.ino); o != nil {
		o.WriteBack() // include stores through shared mappings
	}
	return fileReader{r.ino}.ReadAt(p, off)
}

// fileReader reads only what was written to the file. Shared objects fill
// their pages with it.
type fileReader struct{ ino *vfs.Inode }

func (r fileReader) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.ino.Contents().ReadAt(p, off)
	if n == len(p) {
		return n, nil
	}
	if err == nil {
		err = io.EOF
	}
	return n, err
}

func (p *Process) walker() vfs.Walker {
	p.FS.mu.Lock()
	defer p.FS.mu.Unlock()
	return vfs.Walker{Root: p.FS.Root}
}

func (p *Process) cwd() *vfs.Inode {
	p.FS.mu.Lock()
	defer p.FS.mu.Unlock()
	return p.FS.Cwd
}

// openExec resolves an executable.
func (t *Thread) openExec(name string) (*vfs.Inode, error) {
	n, err := t.walker().Lookup(t.P.cwd(), name, true)
	if err != nil {
		return nil, err
	}
	if n.IsDir() {
		return nil, EACCES
	}
	if !n.IsReg() || n.Data == nil {
		return nil, EACCES
	}
	if err := t.access(n, 1); err != nil {
		return nil, err
	}
	n.SetMapped()
	return n, nil
}

// execve replaces the process image. On success the thread context is set
// to the new entry point.
func (t *Thread) execve(name string, argv, envp []string) error {
	p := t.P
	var ino *vfs.Inode
	var err error
	execPath := name
	for depth := 0; ; depth++ {
		ino, err = t.openExec(name)
		if err != nil {
			return err
		}
		var hdr [256]byte
		n, _ := ino.Data.ReadAt(hdr[:], 0)
		if n >= 2 && hdr[0] == '#' && hdr[1] == '!' {
			if depth > 4 {
				return ELOOP
			}
			line := string(hdr[2:n])
			if i := strings.IndexByte(line, '\n'); i >= 0 {
				line = line[:i]
			}
			line = strings.TrimSpace(line)
			if line == "" {
				return ENOEXEC
			}
			interp, arg := line, ""
			if i := strings.IndexAny(line, " \t"); i >= 0 {
				interp, arg = line[:i], strings.TrimSpace(line[i+1:])
			}
			nargv := []string{interp}
			if arg != "" {
				nargv = append(nargv, arg)
			}
			nargv = append(nargv, name)
			if len(argv) > 1 {
				nargv = append(nargv, argv[1:]...)
			}
			argv = nargv
			name = interp
			continue
		}
		break
	}
	exe := t.exePath(name, ino)
	creds := p.creds()
	secure, err := creds.exec(ino)
	if err != nil {
		return err
	}
	asid, err := p.k.allocASID()
	if err != nil {
		return err
	}
	as, err := mm.New(p.k.M.Mem, asid)
	if err != nil {
		p.k.freeASID(asid)
		return ENOMEM
	}
	if p.personality&ADDR_NO_RANDOMIZE == 0 {
		as.Randomize()
	}
	fail := func(e error) error {
		as.Release()
		p.k.freeASID(asid)
		return e
	}
	open := func(path string) (io.ReaderAt, error) {
		n, err := t.openExec(path)
		if err != nil {
			return nil, err
		}
		return inodeReader{p.k, n}, nil
	}
	img, err := loader.Load(as, inodeReader{p.k, ino}, open)
	if err != nil {
		return fail(loadErrno(err))
	}
	if img.Interp == "" {
		p.k.translateLow(as, inodeReader{p.k, ino})
	}
	top, err := as.SetupStack()
	if err != nil {
		return fail(ENOMEM)
	}
	vdsoBase, err := p.k.mapSpecialPages(as)
	if err != nil {
		return fail(ENOMEM)
	}
	sp, auxv, err := loader.BuildStackAuxv(as, top, img, argv, envp, loader.StackOptions{
		UID: creds.UID, EUID: creds.EUID, GID: creds.GID, EGID: creds.EGID, Secure: secure,
		HWCap: p.k.hwcap(), Platform: elfPlatform, ExecFn: execPath,
		VDSO: vdsoBase,
	})
	if err != nil {
		return fail(E2BIG)
	}

	// Point of no return.
	p.mu.Lock()
	others := make([]*Thread, 0)
	for _, o := range p.threads {
		if o != t {
			others = append(others, o)
		}
	}
	p.mu.Unlock()
	for _, o := range others {
		o.kill.Store(true)
		o.interrupt()
	}
	for _, o := range others {
		for !o.exited.Load() {
			time.Sleep(time.Millisecond)
		}
	}
	t.exitRobustList() // in the old address space
	old := p.MM
	sharedOld := p.mmShared
	p.setMM(as)
	p.mmShared = false
	if old != nil && !sharedOld {
		old.Release()
		p.k.freeASID(old.ASID)
	}
	if secure {
		t.pdeathSig.Store(0)
		// Whoever shares these could still change them under the program.
		p.FS = p.FS.clone()
		p.Sig = p.Sig.clone()
		if p.FDs.refs.Load() > 1 {
			old := p.FDs
			p.FDs = old.Fork()
			old.Release()
		}
	}
	p.mu.Lock()
	p.Creds = creds
	p.mu.Unlock()
	p.FDs.Exec()
	p.stopTimers()
	if !sharedOld {
		p.detachAllShm()
	}
	p.Sig.mu.Lock()
	for i := range p.Sig.act {
		if p.Sig.act[i].Handler != sigIgn {
			p.Sig.act[i] = SigAction{}
		}
		p.Sig.act[i].Flags = 0
	}
	p.Sig.mu.Unlock()
	t.altSP, t.altSize, t.altFlags = 0, 0, SS_DISABLE
	t.clearTID = 0
	p.Exe = exe
	p.Argv = argv
	p.Envp = envp
	p.Auxv = auxv
	p.Comm = path.Base(execPath)
	if len(p.Comm) > 15 {
		p.Comm = p.Comm[:15]
	}
	ppid := 0
	p.mu.Lock()
	p.ran, t.name = true, ""
	if p.parent != nil {
		ppid = p.parent.PID
	}
	p.mu.Unlock()
	winevent.ProcessStarted(&p.k.Events, p.PID, ppid, creds.EUID, p.Exe)
	if p.vforkDone != nil {
		close(p.vforkDone)
		p.vforkDone = nil
	}
	r := vm.NewUserRegs(img.Entry, sp)
	if t.vcpu == nil {
		t.start = r
	} else {
		if err := t.vcpu.SetRegs(&r); err != nil {
			return EIO
		}
		t.regsSet = true
	}
	return nil
}

// exePath returns the path of the executable ino that name leads to, as
// /proc/PID/exe has it: without symbolic links, and for a script it is the
// interpreter.
func (t *Thread) exePath(name string, ino *vfs.Inode) string {
	p, w := t.P, t.walker()
	if n, dir, base, err := w.LookupEntry(p.cwd(), name, true); err == nil && n == ino && dir != nil {
		return path.Join(w.Path(dir), base)
	}
	// A link of /proc has no directory entry. A program that runs itself
	// again through /proc/self/exe stays where it is.
	if n, err := w.Lookup(p.cwd(), p.Exe, true); err == nil && n == ino {
		return p.Exe
	}
	if strings.HasPrefix(name, "/") {
		return path.Clean(name)
	}
	return path.Join(w.Path(p.cwd()), name)
}

func (t *Thread) readStrings(addr uint64) ([]string, error) {
	var out []string
	as := t.P.MM
	for i := 0; addr != 0; i++ {
		if i > 1<<16 {
			return nil, E2BIG
		}
		var b [8]byte
		if err := as.CopyIn(addr+uint64(8*i), b[:]); err != nil {
			return nil, EFAULT
		}
		ptr := binary.LittleEndian.Uint64(b[:])
		if ptr == 0 {
			break
		}
		s, err := as.CopyInString(ptr, 1<<17)
		if err != nil {
			return nil, EFAULT
		}
		out = append(out, s)
	}
	return out, nil
}

// loadErrno is what execve reports for an error of loader.Load. The loader
// wraps the errors of opening the interpreter, so that a missing one is
// ENOENT, as on Linux (shells then say "required file not found"). Anything
// else is ENOEXEC.
func loadErrno(err error) Errno {
	var e Errno
	if errors.As(err, &e) {
		return e
	}
	return ENOEXEC
}

func (t *Thread) sysExecve(pathname, argvp, envpp uint64) uint64 {
	return t.sysExecveat(AT_FDCWD, pathname, argvp, envpp, 0)
}

func (t *Thread) sysExecveat(dirfd int, pathname, argvp, envpp uint64, flags int) uint64 {
	name, err := t.P.MM.CopyInString(pathname, 4096)
	if err != nil {
		return errno(EFAULT)
	}
	if name == "" && flags&AT_EMPTY_PATH != 0 {
		f, err := t.P.FDs.Get(dirfd)
		if err != nil {
			return errno(err)
		}
		name = f.Path
		f.DecRef()
	} else if !strings.HasPrefix(name, "/") && dirfd != AT_FDCWD {
		f, err := t.P.FDs.Get(dirfd)
		if err != nil {
			return errno(err)
		}
		name = path.Join(f.Path, name)
		f.DecRef()
	}
	argv, err := t.readStrings(argvp)
	if err != nil {
		return errno(err)
	}
	envp, err := t.readStrings(envpp)
	if err != nil {
		return errno(err)
	}
	if err := t.execve(name, argv, envp); err != nil {
		return errno(err)
	}
	return 0
}

type cloneArgs struct {
	flags      uint64
	pidfd      uint64
	childTID   uint64
	parentTID  uint64
	exitSignal uint64
	stack      uint64
	stackSize  uint64
	tls        uint64
}

func (t *Thread) sysClone(flags, newsp, ptid, tls, ctid uint64) uint64 {
	if flags&CLONE_PIDFD != 0 && flags&CLONE_PARENT_SETTID != 0 {
		return errno(EINVAL) // both go to ptid
	}
	return t.doClone(cloneArgs{
		flags: flags &^ CSIGNAL, exitSignal: flags & CSIGNAL,
		stack: newsp, parentTID: ptid, tls: tls, childTID: ctid, pidfd: ptid,
	})
}

func (t *Thread) sysClone3(uargs, size uint64) uint64 {
	if size < 64 {
		return errno(EINVAL)
	}
	var b [64]byte
	if err := t.P.MM.CopyIn(uargs, b[:]); err != nil {
		return errno(EFAULT)
	}
	le := binary.LittleEndian
	a := cloneArgs{
		flags: le.Uint64(b[0:]), pidfd: le.Uint64(b[8:]), childTID: le.Uint64(b[16:]),
		parentTID: le.Uint64(b[24:]), exitSignal: le.Uint64(b[32:]), stack: le.Uint64(b[40:]),
		stackSize: le.Uint64(b[48:]), tls: le.Uint64(b[56:]),
	}
	if a.stack != 0 {
		a.stack += a.stackSize
	}
	return t.doClone(a)
}

func (t *Thread) doClone(a cloneArgs) uint64 {
	p := t.P
	k := p.k
	if a.flags&0x7E020000 != 0 {
		k.Unsupported("clone namespaces")
		return errno(EPERM)
	}
	if a.flags&CLONE_PIDFD != 0 && a.flags&CLONE_DETACHED != 0 {
		return errno(EINVAL)
	}
	var regs vm.Regs
	if err := t.vcpu.GetRegs(&regs); err != nil {
		return errno(EIO)
	}
	regs.FinishSyscall(&t.exc)
	regs.SetRet(0)
	if a.stack != 0 {
		regs.SetSp(a.stack)
	}
	if a.flags&CLONE_SETTLS != 0 {
		regs.SetTLS(a.tls)
	}
	if !k.mayAddTask() {
		return errno(EAGAIN) // as from the pids controller of cgroups
	}
	tid := k.allocID()
	nt := &Thread{TID: tid, wake: make(chan struct{}, 1), start: regs}
	nt.sigmask.Store(t.sigmask.Load())
	nt.seccomp.Store(t.seccomp.Load())
	nt.affinity.Store(t.affinity.Load())
	if a.flags&CLONE_CHILD_CLEARTID != 0 {
		nt.clearTID = a.childTID
	}

	if a.flags&CLONE_THREAD != 0 {
		if a.flags&CLONE_VM == 0 || a.flags&CLONE_SIGHAND == 0 {
			return errno(EINVAL)
		}
		nt.P = p
		p.mu.Lock()
		nt.name = t.name
		nt.seccomp.Store(t.seccomp.Load()) // again: not to miss a SECCOMP_FILTER_FLAG_TSYNC
		if p.exiting {
			p.mu.Unlock()
			return errno(EAGAIN)
		}
		p.threads[tid] = nt
		p.mu.Unlock()
	} else {
		np := &Process{
			Done: make(chan struct{}),
			k:    k, PID: tid, PGID: p.PGID, SID: p.SID, parent: p,
			threads: map[int]*Thread{tid: nt}, children: map[int]*Process{},
			Creds: p.Creds, Exe: p.Exe, Argv: p.Argv, Envp: p.Envp, Auxv: p.Auxv, Comm: p.Comm,
			rlimits: map[int][2]uint64{}, start: time.Now(),
			personality: p.personality, parentTID: t.TID,
		}
		np.ctty.Store(p.ctty.Load())
		for k, v := range p.rlimits {
			np.rlimits[k] = v
		}
		if a.flags&CLONE_PARENT != 0 && p.parent != nil {
			p.mu.Lock()
			np.parent, np.parentTID = p.parent, p.parentTID
			p.mu.Unlock()
		}
		if a.flags&CLONE_VM != 0 {
			np.MM = p.MM
			np.mmShared = true
		} else {
			asid, err := k.allocASID()
			if err != nil {
				return errno(EAGAIN)
			}
			child, err := p.MM.Fork(asid)
			if err != nil {
				k.freeASID(asid)
				return errno(ENOMEM)
			}
			np.setMM(child)
			p.forkShm(np)
		}
		if a.flags&CLONE_FILES != 0 {
			p.FDs.refs.Add(1)
			np.FDs = p.FDs
		} else {
			np.FDs = p.FDs.Fork()
		}
		if a.flags&CLONE_FS != 0 {
			np.FS = p.FS
		} else {
			np.FS = p.FS.clone()
		}
		if a.flags&CLONE_SIGHAND != 0 {
			np.Sig = p.Sig
		} else {
			np.Sig = p.Sig.clone()
		}
		np.exitSignal = int(a.exitSignal)
		nt.P = np
		if a.flags&CLONE_VFORK != 0 {
			np.vforkDone = make(chan struct{})
		}
		parent := np.parent
		parent.mu.Lock()
		parent.children[tid] = np
		parent.mu.Unlock()
		k.mu.Lock()
		k.procs[tid] = np
		k.mu.Unlock()
	}
	k.mu.Lock()
	k.threads[tid] = nt
	k.mu.Unlock()
	var tb [4]byte
	binary.LittleEndian.PutUint32(tb[:], uint32(tid))
	if a.flags&CLONE_PARENT_SETTID != 0 {
		p.MM.CopyOut(a.parentTID, tb[:])
	}
	if a.flags&CLONE_CHILD_SETTID != 0 {
		nt.P.MM.CopyOut(a.childTID, tb[:])
	}
	if a.flags&CLONE_PIDFD != 0 {
		// Before the child runs: it may share the memory or the descriptors.
		var th *Thread
		if a.flags&CLONE_THREAD != 0 {
			th = nt
		}
		fd := t.newFD(newPidFD(nt.P, th, 0), true)
		binary.LittleEndian.PutUint32(tb[:], uint32(fd))
		p.MM.CopyOut(a.pidfd, tb[:])
	}
	vforkDone := nt.P.vforkDone
	k.startThread(nt)
	if vforkDone != nil {
		t.blockOn(vforkDone, nt.P, freezeVfork)
	}
	return uint64(tid)
}

// Wait options.
const (
	WNOHANG    = 0x1
	WUNTRACED  = 0x2
	WSTOPPED   = WUNTRACED
	WEXITED    = 0x4
	WCONTINUED = 0x8
	WNOWAIT    = 0x01000000
	WALL       = 0x40000000
	WCLONE     = 0x80000000

	P_ALL   = 0
	P_PID   = 1
	P_PGID  = 2
	P_PIDFD = 3
)

// findWaitable looks for a matching child with a state change that options
// ask for: an exit (if exited), or a stop or continue report (taken unless
// keep).
func (p *Process) findWaitable(match func(*Process) bool, options int, exited, keep bool) (*Process, waitEvent, int, bool) {
	p.mu.Lock()
	kids := make([]*Process, 0, len(p.children))
	for _, c := range p.children {
		if match(c) {
			kids = append(kids, c)
		}
	}
	p.mu.Unlock()
	for _, c := range kids {
		c.mu.Lock()
		z := c.zombie && !c.reaped
		c.mu.Unlock()
		if z && exited {
			return c, waitExited, 0, true
		}
		if ev, sig := c.takeStopEvent(options, keep); ev != 0 {
			return c, ev, sig, true
		}
	}
	return nil, 0, 0, len(kids) > 0
}

func (t *Thread) waitChild(match func(*Process) bool, options int, exited bool) (*Process, waitEvent, int, error) {
	p := t.P
	ch := make(chan struct{}, 1)
	p.childEv.Subscribe(ch)
	defer p.childEv.Unsubscribe(ch)
	for {
		c, ev, sig, any := p.findWaitable(match, options, exited, options&WNOWAIT != 0)
		if c != nil {
			return c, ev, sig, nil
		}
		if !any {
			return nil, 0, 0, ECHILD
		}
		if options&WNOHANG != 0 {
			return nil, 0, 0, nil
		}
		if err := t.Block(ch, -1); err == EINTR {
			return nil, 0, 0, ERESTARTSYS
		}
	}
}

func (t *Thread) sysWait4(pid int, wstatus uint64, options int, rusage uint64) uint64 {
	p := t.P
	match := func(c *Process) bool {
		switch {
		case pid > 0:
			return c.PID == pid
		case pid == 0:
			return c.PGID == p.PGID
		case pid < -1:
			return c.PGID == -pid
		}
		return true
	}
	c, ev, sig, err := t.waitChild(match, options&^WNOWAIT, true)
	if err != nil {
		return errno(err)
	}
	if c == nil {
		return 0
	}
	status := uint32(c.status)
	switch ev {
	case waitStopped:
		status = uint32(sig)<<8 | 0x7f
	case waitContinued:
		status = 0xffff
	}
	if wstatus != 0 {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], status)
		if err := p.MM.CopyOut(wstatus, b[:]); err != nil {
			return errno(EFAULT)
		}
	}
	if rusage != 0 {
		p.MM.CopyOut(rusage, rusageBytes(c.cpuTimes().add(c.childTimes()), c.faults.Load(), c.MM.PeakRSS()))
	}
	if ev == waitExited {
		p.collect(c)
	}
	return uint64(c.PID)
}

func (t *Thread) sysWaitid(idtype, id int, infop uint64, options int, rusage uint64) uint64 {
	p := t.P
	var target *Process
	nonblock := false
	switch idtype {
	case P_ALL, P_PID:
	case P_PGID:
		if id == 0 {
			id = p.PGID
		}
	case P_PIDFD:
		c, nb, err := t.pidfdWaitMatch(id)
		if err != nil {
			return errno(err)
		}
		target, nonblock = c, nb
	default:
		return errno(EINVAL)
	}
	match := func(c *Process) bool {
		switch idtype {
		case P_PID:
			return c.PID == id
		case P_PGID:
			return c.PGID == id
		case P_PIDFD:
			return c == target
		}
		return true
	}
	if options&(WEXITED|WSTOPPED|WCONTINUED) == 0 {
		return errno(EINVAL)
	}
	again := nonblock && options&WNOHANG == 0
	if nonblock {
		options |= WNOHANG
	}
	c, ev, sig, err := t.waitChild(match, options, options&WEXITED != 0)
	if err != nil {
		return errno(err)
	}
	if c == nil {
		if infop != 0 {
			p.MM.CopyOut(infop, make([]byte, 128))
		}
		if again { // a pidfd with PIDFD_NONBLOCK
			return errno(EAGAIN)
		}
		return 0
	}
	if infop != 0 {
		var code, st int32
		switch ev {
		case waitStopped:
			code, st = CLD_STOPPED, int32(sig)
		case waitContinued:
			code, st = CLD_CONTINUED, int32(sig)
		default:
			code, st = CLD_EXITED, int32(c.status>>8&0xff)
			if c.status&0x7f != 0 {
				code, st = CLD_KILLED, int32(c.status&0x7f)
			}
		}
		si := SigInfo{Signo: SIGCHLD, Code: code, PID: int32(c.PID), UID: c.Creds.UID, Status: st}
		p.MM.CopyOut(infop, si.bytes())
	}
	if rusage != 0 {
		p.MM.CopyOut(rusage, rusageBytes(c.cpuTimes().add(c.childTimes()), c.faults.Load(), c.MM.PeakRSS()))
	}
	if ev == waitExited && options&WNOWAIT == 0 {
		p.collect(c)
	}
	return 0
}

func (t *Thread) sysExit(code int) {
	t.exitThread(code & 0xff)
}

func (t *Thread) sysExitGroup(code int) {
	t.P.exitGroup(code&0xff, false)
	t.exitThread(code & 0xff)
}

// Small helpers used across syscalls.
func (t *Thread) readTimeout(ts uint64) (time.Duration, error) {
	if ts == 0 {
		return -1, nil
	}
	var b [16]byte
	if err := t.P.MM.CopyIn(ts, b[:]); err != nil {
		return 0, EFAULT
	}
	sec := int64(binary.LittleEndian.Uint64(b[0:]))
	nsec := int64(binary.LittleEndian.Uint64(b[8:]))
	if sec < 0 || nsec < 0 || nsec >= 1e9 {
		return 0, EINVAL
	}
	return time.Duration(sec)*time.Second + time.Duration(nsec), nil
}

type deadline struct {
	forever bool
	at      time.Duration // monotonicNow
}

func deadlineFrom(d time.Duration) deadline {
	if d < 0 {
		return deadline{forever: true}
	}
	return deadline{at: monotonicAfter(d)}
}

// remaining returns -1 for forever, 0 when expired.
func (d deadline) remaining() time.Duration {
	if d.forever {
		return -1
	}
	r := d.at - monotonicNow()
	if r <= 0 {
		return 0
	}
	return r
}

func cstring(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		return string(b[:i])
	}
	return string(b)
}
