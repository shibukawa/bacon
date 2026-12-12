//go:build windows

package kernel

import (
	"encoding/binary"
	"strconv"
	"sync"

	. "github.com/shibukawa/tct/internal/linux"
	"github.com/shibukawa/tct/internal/vfs"
)

// Pseudo-terminals. Every terminal of the container, whether a guest made it
// by opening /dev/ptmx or the host attached it (docker run -t), is a TTY with
// a number and a node in /dev/pts. The slave side is ttyFile (tty.go); the
// master side of guest terminals is ptmxFile.

const (
	ptyMax = 4096     // kernel.pty.max
	ptyBuf = 64 << 10 // bytes buffered in each direction before writers wait
	ptsGID = 5        // the tty group
	ptsDev = 136      // major number of /dev/pts/N
	ptsMag = 0x1cd1   // DEVPTS_SUPER_MAGIC
)

const (
	TIOCGPTLCK = 0x80045439
	TIOCSIG    = 0x40045436
)

// ptyTable is the devpts instance of a container.
type ptyTable struct {
	mu   sync.Mutex
	dir  *vfs.Inode // root of /dev/pts
	ttys map[int]*TTY
}

func (pt *ptyTable) init() *vfs.Inode {
	pt.dir = vfs.NewDir(vfs.NewFS(""), 0o755)
	pt.ttys = map[int]*TTY{}
	n := vfs.NewInode(pt.dir.FS, S_IFCHR|0o666)
	n.Rdev = mkdev(5, 2)
	pt.dir.SetChild("ptmx", n)
	return pt.dir
}

// add gives t the lowest free number and creates its node.
func (pt *ptyTable) add(t *TTY, uid uint32) error {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	i := 0
	for pt.ttys[i] != nil {
		i++
	}
	if i >= ptyMax {
		return ENOSPC
	}
	n := vfs.NewInode(pt.dir.FS, S_IFCHR|0o620)
	n.Rdev = mkdev(ptsDev, uint32(i))
	n.UID, n.GID = uid, ptsGID
	t.index, t.ino = i, n
	pt.ttys[i] = t
	pt.dir.SetChild(strconv.Itoa(i), n)
	return nil
}

// unlink removes the node of t; its number stays taken.
func (pt *ptyTable) unlink(t *TTY) {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	if name := strconv.Itoa(t.index); pt.dir.Child(name) == t.ino {
		pt.dir.RemoveChild(name)
	}
}

// free makes the number of t available again.
func (pt *ptyTable) free(t *TTY) {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	if pt.ttys[t.index] == t {
		delete(pt.ttys, t.index)
	}
}

// release removes the host terminal t once its process has exited.
func (pt *ptyTable) release(t *TTY) {
	<-t.owner.Done
	t.k.enter()
	defer t.k.leave()
	pt.unlink(t)
	pt.free(t)
}

func (pt *ptyTable) get(i int) *TTY {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	return pt.ttys[i]
}

// openPtmx creates a pseudo-terminal and returns its master side.
func (t *Thread) openPtmx() (FileOps, error) {
	k := t.P.k
	tty := &TTY{k: k, pty: true, locked: true, tio: defaultTermios()}
	if err := k.ptys.add(tty, t.P.Creds.FSUID); err != nil {
		return nil, err
	}
	return &ptmxFile{tty: tty}, nil
}

// openTTY opens the slave side of tty. A session leader without a terminal
// gets it as its controlling terminal unless flags has O_NOCTTY.
func (t *Thread) openTTY(tty *TTY, flags int) (FileOps, error) {
	tty.mu.Lock()
	if tty.pty && (tty.locked || tty.hup) {
		tty.mu.Unlock()
		return nil, EIO
	}
	tty.slaves++
	tty.slaveClosed = false
	if p := t.P; flags&O_NOCTTY == 0 && p.SID == p.PID && tty.sid == 0 &&
		p.ctty.CompareAndSwap(nil, tty) {
		tty.sid, tty.fg = p.SID, p.PGID
	}
	tty.mu.Unlock()
	return &ttyFile{tty: tty}, nil
}

// Release closes one open of the slave side.
func (f *ttyFile) Release() {
	t := f.tty
	t.mu.Lock()
	t.slaves--
	last := t.slaves == 0
	if last {
		t.slaveClosed = true
	}
	free := last && t.pty && t.hup
	t.mu.Unlock()
	if free {
		t.k.ptys.free(t)
	}
	if last && t.pty {
		t.q.Notify()
	}
}

// emit sends output to the terminal's other end. t.mu is held.
func (t *TTY) emit(b []byte) {
	if !t.pty {
		t.out.Write(b)
	} else if len(t.outBuf) < ptyBuf { // an echo nobody reads is dropped
		t.outBuf = append(t.outBuf, b...)
	}
}

// writePty is ttyFile.Write for a terminal with a master in the guest.
func (t *TTY) writePty(th *Thread, file *File, p []byte) (int, error) {
	ch := make(chan struct{}, 1)
	t.q.Subscribe(ch)
	defer t.q.Unsubscribe(ch)
	done := 0
	for done < len(p) {
		t.mu.Lock()
		if t.hup {
			t.mu.Unlock()
			return partial(done, EIO)
		}
		if space := ptyBuf - len(t.outBuf); space > 0 {
			n := min(space, len(p)-done)
			t.outBuf = append(t.outBuf, t.postProcess(p[done:done+n])...)
			done += n
			t.mu.Unlock()
			t.q.Notify()
			continue
		}
		t.mu.Unlock()
		if file.NonBlock() {
			return partial(done, EAGAIN)
		}
		if err := th.Block(ch, -1); err == EINTR {
			return partial(done, ERESTARTSYS)
		}
	}
	return done, nil
}

// partial is the result of a write that stopped after n bytes.
func partial(n int, err error) (int, error) {
	if n > 0 {
		return n, nil
	}
	return 0, err
}

// checkCtty reports whether t is the controlling terminal of the caller, as
// the job control ioctls demand.
func (t *TTY) checkCtty(p *Process) error {
	if p.ctty.Load() != t {
		return ENOTTY
	}
	return nil
}

// acquire makes t the controlling terminal of p (TIOCSCTTY).
func (t *TTY) acquire(p *Process) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	cur := p.ctty.Load()
	if cur == t && t.sid == p.SID {
		return nil
	}
	if p.SID != p.PID || cur != nil || t.sid != 0 {
		return EPERM
	}
	p.ctty.Store(t)
	t.sid, t.fg = p.SID, p.PGID
	return nil
}

// leaveTTY gives up the controlling terminal of p, at its exit or for
// TIOCNOTTY. If p leads the session, the whole session loses the terminal and
// its foreground processes are told.
func (p *Process) leaveTTY(exit bool) {
	t := p.ctty.Swap(nil)
	if t == nil || p.SID != p.PID {
		return
	}
	t.mu.Lock()
	if t.sid != p.SID {
		t.mu.Unlock()
		return
	}
	fg := t.fg
	t.sid, t.fg = 0, 0
	t.mu.Unlock()
	k := p.k
	k.mu.Lock()
	var ps []*Process
	for _, q := range k.procs {
		if q.SID == p.SID {
			q.ctty.CompareAndSwap(t, nil)
		}
		if q.PGID == fg && (q != p || !exit) {
			ps = append(ps, q)
		}
	}
	k.mu.Unlock()
	for _, q := range ps {
		q.signal(SigInfo{Signo: SIGHUP, Code: SI_KERNEL})
		if !exit {
			q.signal(SigInfo{Signo: SIGCONT, Code: SI_KERNEL})
		}
	}
}

// ptmxFile is the master side of a pseudo-terminal.
type ptmxFile struct {
	fileBase
	tty *TTY
}

func (f *ptmxFile) Queue() *WaitQueue { return &f.tty.q }

func (f *ptmxFile) Readiness(mask uint32) uint32 {
	t := f.tty
	t.mu.Lock()
	defer t.mu.Unlock()
	var r uint32
	if len(t.outBuf) > 0 {
		r |= POLLIN | POLLRDNORM
	}
	if len(t.cooked) < ptyBuf {
		r |= POLLOUT | POLLWRNORM
	}
	if t.slaveClosed {
		r |= POLLHUP
	}
	return r & (mask | POLLHUP)
}

func (f *ptmxFile) Read(th *Thread, file *File, p []byte) (int, error) {
	t := f.tty
	ch := make(chan struct{}, 1)
	t.q.Subscribe(ch)
	defer t.q.Unsubscribe(ch)
	for {
		t.mu.Lock()
		if len(t.outBuf) > 0 {
			full := len(t.outBuf) >= ptyBuf
			n := copy(p, t.outBuf)
			if t.outBuf = t.outBuf[n:]; len(t.outBuf) == 0 {
				t.outBuf = nil
			}
			t.mu.Unlock()
			if full {
				t.q.Notify()
			}
			return n, nil
		}
		closed := t.slaveClosed
		t.mu.Unlock()
		if closed {
			return 0, EIO
		}
		if file.NonBlock() {
			return 0, EAGAIN
		}
		if err := th.Block(ch, -1); err == EINTR {
			return 0, ERESTARTSYS
		}
	}
}

func (f *ptmxFile) Write(th *Thread, file *File, p []byte) (int, error) {
	t := f.tty
	ch := make(chan struct{}, 1)
	t.q.Subscribe(ch)
	defer t.q.Unsubscribe(ch)
	done := 0
	for done < len(p) {
		t.mu.Lock()
		room := len(t.cooked) < ptyBuf
		t.mu.Unlock()
		if room {
			n := min(4096, len(p)-done)
			t.input(p[done : done+n])
			done += n
			continue
		}
		if file.NonBlock() {
			return partial(done, EAGAIN)
		}
		if err := th.Block(ch, -1); err == EINTR {
			return partial(done, ERESTARTSYS)
		}
	}
	return done, nil
}

// Release hangs up the terminal.
func (f *ptmxFile) Release() {
	t := f.tty
	t.k.ptys.unlink(t)
	t.mu.Lock()
	t.hup = true
	sid, free := t.sid, t.slaves == 0
	t.mu.Unlock()
	if free {
		t.k.ptys.free(t)
	}
	t.q.Notify()
	if sid == 0 {
		return
	}
	if p := t.k.Process(sid); p != nil {
		p.signal(SigInfo{Signo: SIGHUP, Code: SI_KERNEL})
		p.signal(SigInfo{Signo: SIGCONT, Code: SI_KERNEL})
	}
}

func (f *ptmxFile) Ioctl(th *Thread, file *File, cmd, arg uint64) (uint64, error) {
	t := f.tty
	mm := th.P.MM
	putInt := func(v int) (uint64, error) {
		return 0, mm.CopyOut(arg, binary.LittleEndian.AppendUint32(nil, uint32(v)))
	}
	switch cmd {
	case TIOCGPTN:
		return putInt(t.index)
	case TIOCSPTLCK:
		var b [4]byte
		if err := mm.CopyIn(arg, b[:]); err != nil {
			return 0, EFAULT
		}
		t.mu.Lock()
		t.locked = binary.LittleEndian.Uint32(b[:]) != 0
		t.mu.Unlock()
		return 0, nil
	case TIOCGPTLCK:
		t.mu.Lock()
		v := 0
		if t.locked {
			v = 1
		}
		t.mu.Unlock()
		return putInt(v)
	case TIOCGPTPEER:
		flags := int(arg)
		ops, err := th.openTTY(t, flags)
		if err != nil {
			return 0, err
		}
		pf := NewFile(devFile{ops, t.ino}, t.ino, flags, "/dev/pts/"+strconv.Itoa(t.index))
		fd, err := th.P.FDs.Install(pf, 0, flags&O_CLOEXEC != 0, th.P.fdLimit())
		return uint64(fd), err
	case TIOCSIG:
		if arg < 1 || arg > 64 {
			return 0, EINVAL
		}
		t.signalFg(int(arg))
		return 0, nil
	case FIONREAD:
		t.mu.Lock()
		n := len(t.outBuf)
		t.mu.Unlock()
		return putInt(n)
	case TIOCGPGRP:
		t.mu.Lock()
		fg := t.fg
		t.mu.Unlock()
		return putInt(fg)
	case TCFLSH:
		// Input of one side is output of the other.
		if arg < 2 {
			arg = 1 - arg
		}
		return 0, t.flush(arg)
	}
	return (&ttyFile{tty: t}).Ioctl(th, file, cmd, arg)
}

// flush discards queued data: 0 the slave's input, 1 its output, 2 both.
func (t *TTY) flush(what uint64) error {
	if what > 2 {
		return EINVAL
	}
	t.mu.Lock()
	if what != 1 {
		t.cooked, t.line, t.eofs = nil, nil, nil
	}
	if what != 0 {
		t.outBuf = nil
	}
	t.mu.Unlock()
	t.q.Notify()
	return nil
}
