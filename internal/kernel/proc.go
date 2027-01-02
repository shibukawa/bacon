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
	if r.ino.Host != "" || r.ino.Remote != nil {
		return 0
	}
	return r.ino.Ino
}

// PageKey offers pages of unmodified image files to the cross-container
// page cache. Their data is a range of the immutable layer tar, or a file
// of a file system image mounted from one (blockData).
func (r inodeReader) PageKey(off, size int64) (pcache.Key, func([]byte), bool) {
	if r.ino.Host != "" || r.ino.Remote != nil {
		return pcache.Key{}, nil, false
	}
	data := r.ino.Contents()
	if d, ok := data.(*blockData); ok {
		return d.PageKey(off, size)
	}
	b, ok := data.(*vfs.BlobData)
	if !ok || b.Layer == 0 || off < 0 || off >= b.N {
		return pcache.Key{}, nil, false
	}
	n := min(b.N-off, size)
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
	return vfs.Walker{Root: p.FS.Root, Mounts: p.mounts.Load()}
}

func (p *Process) cwd() *vfs.Inode {
	p.FS.mu.Lock()
	defer p.FS.mu.Unlock()
	return p.FS.Cwd
}

// cwdPath returns the path of the working directory, as w.Path would. It
// is kept: a program that works in a directory (PostgreSQL in its data
// directory) opens many files by relative paths, and each open file
// needs the whole path.
func (p *Process) cwdPath(w vfs.Walker) string {
	gen := vfs.TreeGen()
	c := p.FS
	c.mu.Lock()
	cwd := c.Cwd
	if c.pathCwd == cwd && c.pathRoot == w.Root && c.pathGen == gen {
		s := c.path
		c.mu.Unlock()
		return s
	}
	c.mu.Unlock()
	s := w.Path(cwd)
	c.mu.Lock()
	c.path, c.pathCwd, c.pathRoot, c.pathGen = s, cwd, w.Root, gen
	c.mu.Unlock()
	return s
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
	// A program that runs may not be written, nor one open to write run.
	if err := ino.DenyWrite(); err != nil {
		return err
	}
	as, err := mm.New(p.k.M.Mem, asid)
	if err != nil {
		ino.AllowWrite()
		return ENOMEM
	}
	if p.personality&ADDR_NO_RANDOMIZE == 0 {
		as.Randomize()
	}
	fail := func(e error) error {
		as.Release()
		ino.AllowWrite()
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
	phdrs := p.k.translateLow(as, inodeReader{p.k, ino})
	top, err := as.SetupStack()
	if err != nil {
		return fail(ENOMEM)
	}
	vdsoBase, err := p.k.mapSpecialPages(as)
	if err != nil {
		return fail(ENOMEM)
	}
	sp, err := loader.BuildStack(as, top, img, argv, envp, loader.StackOptions{
		UID: creds.UID, EUID: creds.EUID, GID: creds.GID, EGID: creds.EGID, Secure: secure,
		HWCap: p.k.hwcap(), Platform: elfPlatform, ExecFn: execPath,
		VDSO: vdsoBase, Phdrs: phdrs,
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
	was := t.TID
	t.lead()
	// The robust list is in the old program's memory (Linux: exec_mm_release).
	t.releaseRobust()
	old := p.MM
	sharedOld := p.mmShared
	p.setMM(as)
	p.mmShared = false
	if old != nil && !sharedOld {
		old.Release()
	}
	if sharedOld {
		p.k.mmBorrowers.Add(-1)
	}
	if secure {
		p.deathSig.Store(0)
		// Whoever shares these could still change them under the program.
		p.FS = p.FS.clone()
		p.Sig = p.Sig.clone()
	}
	// The table of the thread is the process's now that it is the only one.
	if t.fds != nil {
		old := p.FDs
		p.FDs, t.fds = t.fds, nil
		old.Release()
	}
	// Exec closes its close-on-exec descriptors in a table of its own, as
	// Linux unshares it: not in those of the processes it shared it with.
	p.unshareFiles()
	if s := p.k.selinux; s != nil && creds.seExec == "" {
		// The domain the program starts in, as SELinux would move it.
		creds.seExec = s.execDomain(*creds.selinuxCurrent(), s.labelOf(exe, ino))
	}
	creds.selinuxExec()
	p.startStack.Store(sp)
	p.mu.Lock()
	p.Creds = creds
	p.mu.Unlock()
	p.undumpable.Store(secure)
	p.FDs.Exec()
	p.stopTimers()
	p.dropAIO()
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
	p.setExeIno(ino)
	p.Argv = argv
	p.builtin = t.builtinFor(exe, argv)
	p.Envp = envp
	p.auxv = img.Auxv
	p.args = [2]uint64{img.ArgStart, img.ArgEnd}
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
		t.traceExec(was)
	}
	return nil
}

// lead gives the last thread of a process, which runs another program, the ID
// of the process, if it was not the first thread.
func (t *Thread) lead() {
	p := t.P
	if t.TID == p.PID {
		return
	}
	p.k.mu.Lock()
	p.mu.Lock()
	delete(p.k.threads, t.TID)
	delete(p.threads, t.TID)
	p.k.traceMu.Lock()
	if tr := p.leadTrace; tr != nil && tr.by != nil { // of the thread whose ID this is
		delete(tr.by.P.tracees, tr.tid)
		tr.by = nil
	}
	p.leadTrace = nil
	if tr := t.trace.Load(); tr != nil {
		delete(tr.by.P.tracees, tr.tid)
		tr.tid = p.PID
		tr.by.P.tracees[tr.tid] = tr
	}
	t.TID = p.PID
	p.k.traceMu.Unlock()
	p.k.threads[t.TID] = t
	p.threads[t.TID] = t
	p.mu.Unlock()
	p.k.mu.Unlock()
}

// traceExec tells the tracer that the thread, whose ID was was, runs another
// program.
func (t *Thread) traceExec(was int) {
	tr := t.trace.Load()
	switch {
	case tr == nil:
	case tr.opts&(1<<eventExec) != 0:
		t.traceEvent(eventExec, uint64(was))
	case !tr.seized:
		t.signalThread(SigInfo{Signo: SIGTRAP, Code: SI_USER, PID: int32(t.P.PID)})
	}
}

// exePath returns the path of the executable ino that name leads to, as
// /proc/PID/exe has it: without symbolic links, and for a script it is the
// interpreter.
func (t *Thread) exePath(name string, ino *vfs.Inode) string {
	p, w := t.P, t.walker()
	// By the way to it: a program in a bound directory (Android's APEXes)
	// is named where it was run from, which its linker goes by.
	if at, n, err := w.Canonical(p.cwd(), p.cwdPath(w), name); err == nil && n == ino {
		return at
	}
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
	return path.Join(p.cwdPath(w), name)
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
	if flags&^(AT_EMPTY_PATH|AT_SYMLINK_NOFOLLOW) != 0 {
		return errno(EINVAL)
	}
	name, err := t.str(pathname)
	if err != nil {
		return errno(err)
	}
	if name == "" && flags&AT_EMPTY_PATH != 0 {
		f, err := t.FDs().Get(dirfd)
		if err != nil {
			return errno(err)
		}
		name = f.Path
		f.DecRef()
	} else if !strings.HasPrefix(name, "/") && dirfd != AT_FDCWD {
		f, err := t.FDs().Get(dirfd)
		if err != nil {
			return errno(err)
		}
		name = path.Join(f.Path, name)
		f.DecRef()
	}
	if flags&AT_SYMLINK_NOFOLLOW != 0 && name != "" {
		// The last component may not be a symbolic link, wherever it
		// would lead.
		if n, err := t.lookupAt(AT_FDCWD, name, false, 0); err == nil && n.Mode&S_IFMT == S_IFLNK {
			return errno(ELOOP)
		}
	}
	argv, err := t.readStrings(argvp)
	if err != nil {
		return errno(err)
	}
	if len(argv) == 0 {
		// As Linux 5.18: a program run without argv[0] gets an empty one,
		// so that argv[1] is not the first of envp (CVE-2021-4034).
		argv = []string{""}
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
	return t.doClone(cloneArgs{
		flags: flags &^ CSIGNAL, exitSignal: flags & CSIGNAL, pidfd: ptid,
		stack: newsp, parentTID: ptid, tls: tls, childTID: ctid,
	})
}

func (t *Thread) sysClone3(uargs, size uint64) uint64 {
	// As copy_clone_args_from_user: the size of a version of struct
	// clone_args, read in full; what this kernel does not know must be zero.
	if size > 4096 {
		return errno(E2BIG)
	}
	if size < 64 {
		return errno(EINVAL)
	}
	b := make([]byte, size)
	if err := t.P.MM.CopyIn(uargs, b); err != nil {
		return errno(EFAULT)
	}
	le := binary.LittleEndian
	for _, c := range b[min(size, 88):] {
		if c != 0 {
			return errno(E2BIG)
		}
	}
	if size >= 80 && (le.Uint64(b[64:]) != 0 || le.Uint64(b[72:]) != 0) { // set_tid, set_tid_size
		t.P.k.Unsupported("clone3 set_tid")
		return errno(EINVAL)
	}
	a := cloneArgs{
		flags: le.Uint64(b[0:]), pidfd: le.Uint64(b[8:]), childTID: le.Uint64(b[16:]),
		parentTID: le.Uint64(b[24:]), exitSignal: le.Uint64(b[32:]), stack: le.Uint64(b[40:]),
		stackSize: le.Uint64(b[48:]), tls: le.Uint64(b[56:]),
	}
	if a.exitSignal&^CSIGNAL != 0 || a.exitSignal > 64 {
		return errno(EINVAL)
	}
	if (a.stack == 0) != (a.stackSize == 0) {
		return errno(EINVAL)
	}
	if a.stack != 0 {
		a.stack += a.stackSize
	}
	return t.doClone(a)
}

func (t *Thread) doClone(a cloneArgs) uint64 {
	p := t.P
	k := p.k
	if a.flags&(CLONE_NEWNS|CLONE_FS) == CLONE_NEWNS|CLONE_FS ||
		a.flags&CLONE_SIGHAND != 0 && a.flags&CLONE_VM == 0 {
		return errno(EINVAL)
	}
	if a.flags&0x7E020000 != 0 {
		k.Unsupported("clone namespaces")
		return errno(EPERM)
	}
	if a.flags&CLONE_PIDFD != 0 && (a.flags&(CLONE_THREAD|CLONE_DETACHED) != 0 ||
		a.flags&CLONE_PARENT_SETTID != 0 && a.pidfd == a.parentTID) {
		return errno(EINVAL)
	}
	if a.flags&CLONE_PIDFD != 0 { // Linux writes the pidfd before the child exists
		if err := p.MM.CopyOut(a.pidfd, make([]byte, 4)); err != nil {
			return errno(EFAULT)
		}
	}
	if !k.mayAddTask() {
		return errno(EAGAIN)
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
	tid := k.allocID()
	nt := &Thread{TID: tid, wake: make(chan struct{}, 1), start: regs}
	// Runnable from the start, as on Linux: until it first runs, /proc
	// would say it sleeps, and a parent that waits for its children to
	// sleep (in a futex, say) would go on before they are there.
	nt.cpu.enter(cpuReady)
	nt.sigmask.Store(t.sigmask.Load())
	nt.seccomp.Store(t.seccomp.Load())
	nt.sched = t.getSched()
	nt.timerSlack.Store(t.slack()) // as copy_process: the creator's current slack is both
	nt.defaultSlack.Store(t.slack())
	if a.flags&CLONE_CHILD_CLEARTID != 0 {
		nt.clearTID = a.childTID
	}

	if a.flags&CLONE_THREAD != 0 {
		if a.flags&CLONE_VM == 0 || a.flags&CLONE_SIGHAND == 0 {
			return errno(EINVAL)
		}
		nt.P = p
		if a.flags&CLONE_FILES == 0 {
			nt.fds = t.FDs().Fork()
		} else if t.fds != nil {
			t.fds.refs.Add(1)
			nt.fds = t.fds
		}
		p.mu.Lock()
		nt.name = t.name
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
			Creds: p.Creds, Exe: p.Exe, Argv: p.Argv, Envp: p.Envp, Comm: p.Comm,
			rlimits: map[int][2]uint64{}, start: time.Now(),
			personality: p.personality, auxv: p.auxv, args: p.args,
		}
		np.undumpable.Store(p.undumpable.Load())
		np.oomScoreAdj.Store(p.oomScoreAdj.Load())
		if ino := p.exeIno.Load(); ino != nil {
			ino.DenyWrite() // the child runs the program too; it is denied already
			np.exeIno.Store(ino)
		}
		np.mounts.Store(p.mounts.Load()) // the same namespace
		np.startStack.Store(p.startStack.Load())
		k.cgroupJoin(np, p)
		np.maker.Store(t)
		np.ctty.Store(p.ctty.Load())
		for k, v := range p.rlimits {
			np.rlimits[k] = v
		}
		if a.flags&CLONE_PARENT != 0 && p.parent != nil {
			np.parent = p.parent
			np.maker.Store(p.maker.Load())
		}
		if a.flags&CLONE_VM != 0 {
			np.MM = p.MM
			np.mmShared = true
			k.mmBorrowers.Add(1)
		} else {
			child, err := p.MM.Fork(asid)
			if err != nil {
				return errno(ENOMEM)
			}
			np.setMM(child)
			p.forkShm(np)
		}
		if fds := t.FDs(); a.flags&CLONE_FILES != 0 {
			fds.refs.Add(1)
			np.FDs = fds
		} else {
			np.FDs = fds.Fork()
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
	pidfd := -1
	if a.flags&CLONE_PIDFD != 0 {
		pidfd = int(int64(t.newFD(newPidFile(nt.P, 0), true)))
	}
	var tb [4]byte
	binary.LittleEndian.PutUint32(tb[:], uint32(tid))
	if a.flags&CLONE_PARENT_SETTID != 0 {
		p.MM.CopyOut(a.parentTID, tb[:])
	}
	if a.flags&CLONE_CHILD_SETTID != 0 {
		nt.P.MM.CopyOut(a.childTID, tb[:])
	}
	if pidfd >= 0 {
		binary.LittleEndian.PutUint32(tb[:], uint32(pidfd))
		p.MM.CopyOut(a.pidfd, tb[:])
	}
	vforkDone := nt.P.vforkDone
	event := t.traceChild(nt, a.flags, a.exitSignal)
	k.startThread(nt)
	if event != 0 {
		t.traceEvent(event, uint64(tid))
	}
	if vforkDone != nil && a.flags&CLONE_VFORK != 0 {
		t.blockOn(vforkDone, nt.P, freezeVfork)
		t.traceEvent(eventVforkDone, uint64(tid))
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

// waited is what a wait call reports.
type waited struct {
	p      *Process
	pid    int // of p, or of a traced thread
	status uint32
	code   int32  // CLD_*
	st     int32  // what si_status has
	reap   func() // after it was reported; may be nil
}

// ended fills in how a process or thread with the wait status ended.
func (w *waited) ended(status int) {
	w.status = uint32(status)
	w.code, w.st = CLD_EXITED, int32(status>>8&0xff)
	if status&0x7f != 0 {
		w.code, w.st = CLD_KILLED, int32(status&0x7f)
	}
}

// findWaitable looks for a matching child or traced thread with a state
// change that options ask for: an exit (if exited), or a stop or continue
// report (taken unless keep). any reports whether one matches at all.
func (p *Process) findWaitable(match func(pid, pgid int) bool, options int, exited, keep bool) (w *waited, any bool) {
	p.mu.Lock()
	kids := make([]*Process, 0, len(p.children))
	for _, c := range p.children {
		if match(c.PID, c.PGID) {
			kids = append(kids, c)
		}
	}
	p.mu.Unlock()
	for _, c := range kids {
		c.mu.Lock()
		z, status := c.zombie && !c.reaped && !c.held, c.status
		c.mu.Unlock()
		if z && exited {
			w := &waited{p: c, pid: c.PID}
			w.ended(status)
			if !keep {
				w.reap = func() { p.collect(c) }
			}
			return w, true
		}
		switch ev, sig := c.takeStopEvent(p, options, keep); ev {
		case waitStopped:
			return &waited{p: c, pid: c.PID, status: uint32(sig)<<8 | 0x7f, code: CLD_STOPPED, st: int32(sig)}, true
		case waitContinued:
			return &waited{p: c, pid: c.PID, status: 0xffff, code: CLD_CONTINUED, st: int32(sig)}, true
		}
	}
	w, any = p.findTracee(match, exited, keep)
	return w, any || len(kids) > 0
}

// waitChild waits for what findWaitable finds; nil means nothing yet
// (WNOHANG).
func (t *Thread) waitChild(match func(pid, pgid int) bool, options int, exited bool) (*waited, error) {
	p := t.P
	ch := make(chan struct{}, 1)
	p.childEv.Subscribe(ch)
	defer p.childEv.Unsubscribe(ch)
	for {
		w, any := p.findWaitable(match, options, exited, options&WNOWAIT != 0)
		if w != nil {
			return w, nil
		}
		if !any {
			return nil, ECHILD
		}
		if options&WNOHANG != 0 {
			return nil, nil
		}
		if err := t.Block(ch, -1); err == EINTR {
			return nil, ERESTARTSYS
		}
	}
}

func (t *Thread) sysWait4(pid int, wstatus uint64, options int, rusage uint64) uint64 {
	p := t.P
	match := func(id, pgid int) bool {
		switch {
		case pid > 0:
			return id == pid
		case pid == 0:
			return pgid == p.PGID
		case pid < -1:
			return pgid == -pid
		}
		return true
	}
	w, err := t.waitChild(match, options&^WNOWAIT, true)
	if err != nil {
		return errno(err)
	}
	if w == nil {
		return 0
	}
	if wstatus != 0 {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], w.status)
		if err := p.MM.CopyOut(wstatus, b[:]); err != nil {
			return errno(EFAULT)
		}
	}
	if rusage != 0 {
		p.MM.CopyOut(rusage, rusageBytes(w.p.cpuTimes().add(w.p.childTimes()), w.p.faults.Load(), w.p.MM.PeakRSS()))
	}
	if w.reap != nil {
		w.reap()
	}
	return uint64(w.pid)
}

func (t *Thread) sysWaitid(idtype, id int, infop uint64, options int, rusage uint64) uint64 {
	p := t.P
	if idtype == P_PIDFD {
		c, f, err := t.pidfdProcess(id)
		if err != nil {
			return errno(err)
		}
		if f.NonBlock() && options&WNOHANG == 0 {
			// A nonblocking pidfd says so instead of waiting.
			select {
			case <-c.Done:
			default:
				return errno(EAGAIN)
			}
		}
		idtype, id = P_PID, c.PID
	}
	match := func(pid, pgid int) bool {
		switch idtype {
		case P_PID:
			return pid == id
		case P_PGID:
			return pgid == id
		}
		return true
	}
	if options&(WEXITED|WSTOPPED|WCONTINUED) == 0 {
		return errno(EINVAL)
	}
	w, err := t.waitChild(match, options, options&WEXITED != 0)
	if err != nil {
		return errno(err)
	}
	if w == nil {
		if infop != 0 {
			p.MM.CopyOut(infop, make([]byte, 128))
		}
		return 0
	}
	if infop != 0 {
		si := SigInfo{Signo: SIGCHLD, Code: w.code, PID: int32(w.pid), UID: w.p.Creds.UID, Status: w.st}
		p.MM.CopyOut(infop, si.bytes())
	}
	if rusage != 0 {
		p.MM.CopyOut(rusage, rusageBytes(w.p.cpuTimes().add(w.p.childTimes()), w.p.faults.Load(), w.p.MM.PeakRSS()))
	}
	if w.reap != nil {
		w.reap()
	}
	return 0
}

func (t *Thread) sysExit(code int) {
	t.traceExit(code&0xff<<8, true)
	t.exitThread(code & 0xff)
}

func (t *Thread) sysExitGroup(code int) {
	t.traceExit(code&0xff<<8, true)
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

// waitUntil is the deadline of a system call that waits for d. If the call
// was interrupted and runs again, the time it has waited already counts.
func (t *Thread) waitUntil(d time.Duration) deadline {
	if !t.resumed {
		t.until = deadlineFrom(d)
	}
	return t.until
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

// unshareFiles gives p a descriptor table of its own if it shares one
// (CLONE_FILES) with other processes.
func (p *Process) unshareFiles() {
	if p.FDs.refs.Load() > 1 {
		old := p.FDs
		p.FDs = old.Fork()
		old.Release()
	}
}

// unshareFiles is unshare(CLONE_FILES): the thread gets a descriptor table
// of its own if it shares one, with other threads or processes.
func (t *Thread) unshareFiles() {
	p := t.P
	if t.fds != nil {
		if t.fds.refs.Load() > 1 {
			old := t.fds
			t.fds = old.Fork()
			old.Release()
		}
		return
	}
	p.mu.Lock()
	threads := len(p.threads)
	p.mu.Unlock()
	if threads > 1 {
		t.fds = p.FDs.Fork()
		return
	}
	p.unshareFiles()
}

// setExeIno makes ino, denied writing by execve, the program that p runs, and
// lets the one before be written again.
func (p *Process) setExeIno(ino *vfs.Inode) {
	if old := p.exeIno.Swap(ino); old != nil {
		old.AllowWrite()
	}
}
