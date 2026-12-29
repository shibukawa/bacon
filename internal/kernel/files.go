package kernel

import (
	"crypto/rand"
	"encoding/binary"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vfs"
)

func timeNs(t time.Time) int64 { return t.UnixNano() }

func inodeStat(n *vfs.Inode) Stat {
	var dev uint64 = 0x800
	if n.FS != nil {
		dev = n.FS.Dev
	}
	size := n.Size()
	s := Stat{
		Dev: dev, Ino: n.Ino, Mode: n.Mode, Nlink: n.Nlink, UID: n.UID, GID: n.GID,
		Rdev: n.Rdev, Size: size, Blksize: 4096, Blocks: (size + 511) / 512,
		Atime: timeNs(n.Atime), Mtime: timeNs(n.Mtime), Ctime: timeNs(n.Ctime),
	}
	if fn := fuseNodeOf(n); fn != nil {
		fn.stat(&s) // the daemon's inode number and blocks
	}
	return s
}

// ---- regular files ----

type regFile struct {
	fileBase
	ino     *vfs.Inode
	release func() // closes the host file; may be nil
}

func (r *regFile) Release() {
	if r.release != nil {
		r.release()
	}
}

func (r *regFile) data(write bool) (vfs.Data, vfs.WritableData, error) {
	if write {
		w, err := r.ino.Writable()
		return w, w, err
	}
	return r.ino.Data, nil, nil
}

func (r *regFile) Read(t *Thread, f *File, p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := r.Pread(t, f, p, f.Off)
	f.Off += int64(n)
	return n, err
}

func (r *regFile) Pread(t *Thread, f *File, p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, EINVAL
	}
	if !inMemory(r.ino.Data) {
		defer t.cpu.enter(t.cpu.enter(cpuFile))
	}
	if o := t.P.k.sharedObject(r.ino); o != nil {
		o.WriteBack() // make mmap writes visible to read(2)
	}
	n, err := r.ino.Data.ReadAt(p, off)
	if err != nil && err != io.EOF && n == 0 {
		if e, ok := err.(Errno); ok {
			return 0, e
		}
		return 0, EIO
	}
	if n > 0 {
		if !inMemory(r.ino.Data) {
			t.P.fileRead(n)
		}
		t.P.k.fileEvent(r.ino, f.at, IN_ACCESS)
	}
	return n, nil
}

func (r *regFile) Write(t *Thread, f *File, p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Flags()&O_APPEND != 0 {
		f.Off = r.ino.Size()
	}
	n, err := r.Pwrite(t, f, p, f.Off)
	f.Off += int64(n)
	return n, err
}

func (r *regFile) Pwrite(t *Thread, f *File, p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, EINVAL
	}
	if err := sealsAllowWrite(r.ino, off, int64(len(p))); err != nil {
		return 0, err
	}
	_, w, err := r.data(true)
	if err != nil {
		return 0, err
	}
	if !inMemory(w) {
		defer t.cpu.enter(t.cpu.enter(cpuFile))
	}
	n, err := w.WriteAt(p, off)
	t.P.k.fileWritten(r.ino, p[:n], off)
	t.written(r.ino)
	if n > 0 && !inMemory(w) {
		t.P.fileWrote(n)
	}
	if err != nil {
		if e, ok := err.(Errno); ok && e == ENOSPC { // a full tmpfs
			return n, e
		}
		return n, EIO
	}
	r.ino.Mtime = time.Now()
	r.ino.Ctime = r.ino.Mtime
	if n > 0 {
		t.P.k.fileEvent(r.ino, f.at, IN_MODIFY)
	}
	if f.Flags()&O_DSYNC != 0 { // also set in O_SYNC
		if err := r.ino.Sync(); err != nil {
			return n, err
		}
	}
	return n, nil
}

func (r *regFile) Seek(f *File, off int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return seekCommon(&f.Off, r.ino.Size(), off, whence)
}

func seekCommon(cur *int64, size, off int64, whence int) (int64, error) {
	var n int64
	switch whence {
	case 0:
		n = off
	case 1:
		n = *cur + off
	case 2:
		n = size + off
	case 3: // SEEK_DATA
		if off >= size {
			return 0, ENXIO
		}
		n = off
	case 4: // SEEK_HOLE
		if off >= size {
			return 0, ENXIO
		}
		n = size
	default:
		return 0, EINVAL
	}
	if n < 0 {
		return 0, EINVAL
	}
	*cur = n
	return n, nil
}

func (r *regFile) Stat(f *File) (Stat, error) { return inodeStat(r.ino), nil }

func (r *regFile) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	const FIONREAD = 0x541B
	if cmd == FIONREAD {
		f.mu.Lock()
		n := r.ino.Size() - f.Off
		f.mu.Unlock()
		if n < 0 {
			n = 0
		}
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(n))
		return 0, t.P.MM.CopyOut(arg, b[:])
	}
	return 0, ENOTTY
}

// ---- generated (procfs) files: content snapshot at open ----

type genFile struct {
	fileBase
	ino  *vfs.Inode
	mu   sync.Mutex
	data []byte
	read bool // data has been read from its start
}

func (g *genFile) Read(t *Thread, f *File, p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, _ := g.Pread(t, f, p, f.Off)
	f.Off += int64(n)
	return n, nil
}

func (g *genFile) Pread(t *Thread, f *File, p []byte, off int64) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if off == 0 {
		// Reading from the start again gives the current contents; top and
		// others keep their files open.
		if g.read && g.ino != nil && g.ino.Gen != nil {
			g.data = g.ino.Gen()
		}
		g.read = true
	}
	if off >= int64(len(g.data)) {
		return 0, nil
	}
	return copy(p, g.data[off:]), nil
}

func (g *genFile) Write(t *Thread, f *File, p []byte) (int, error) {
	if g.ino != nil && g.ino.Put != nil {
		if err := g.ino.Put(p); err != nil {
			return 0, err
		}
	}
	return len(p), nil // without Put, writes to /proc/sys etc are accepted and ignored
}

func (g *genFile) Seek(f *File, off int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	g.mu.Lock()
	size := int64(len(g.data))
	g.mu.Unlock()
	return seekCommon(&f.Off, size, off, whence)
}

func (g *genFile) Stat(f *File) (Stat, error) { return inodeStat(g.ino), nil }

// ---- directories ----

type dirFile struct {
	fileBase
	ino *vfs.Inode
}

func (d *dirFile) Read(*Thread, *File, []byte) (int, error) { return 0, EISDIR }
func (d *dirFile) Write(*Thread, *File, []byte) (int, error) {
	return 0, EISDIR
}
func (d *dirFile) Stat(f *File) (Stat, error) { return inodeStat(d.ino), nil }
func (d *dirFile) Seek(f *File, off int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if whence != 0 || off < 0 {
		return 0, EINVAL
	}
	f.Off = off
	if off == 0 {
		f.dirNames = nil
	}
	return off, nil
}

// ---- simple character devices ----

type devNull struct{ fileBase }

func (devNull) Read(*Thread, *File, []byte) (int, error)         { return 0, nil }
func (devNull) Write(_ *Thread, _ *File, p []byte) (int, error)  { return len(p), nil }
func (devNull) Pread(*Thread, *File, []byte, int64) (int, error) { return 0, nil }
func (devNull) Pwrite(_ *Thread, _ *File, p []byte, _ int64) (int, error) {
	return len(p), nil
}
func (devNull) Seek(*File, int64, int) (int64, error) { return 0, nil }

type devZero struct{ fileBase }

func (devZero) Read(_ *Thread, _ *File, p []byte) (int, error) { clear(p); return len(p), nil }
func (devZero) Write(_ *Thread, _ *File, p []byte) (int, error) {
	return len(p), nil
}
func (devZero) Pread(_ *Thread, _ *File, p []byte, _ int64) (int, error) {
	clear(p)
	return len(p), nil
}
func (devZero) Seek(*File, int64, int) (int64, error) { return 0, nil }

type devFull struct{ devZero }

func (devFull) Write(*Thread, *File, []byte) (int, error) { return 0, ENOSPC }

type devRandom struct{ fileBase }

func (devRandom) Read(_ *Thread, _ *File, p []byte) (int, error) {
	rand.Read(p)
	return len(p), nil
}
func (devRandom) Write(_ *Thread, _ *File, p []byte) (int, error) { return len(p), nil }
func (devRandom) Seek(*File, int64, int) (int64, error)           { return 0, nil }

// devStat wraps a device to report the inode's stat.
type devFile struct {
	FileOps
	ino *vfs.Inode
}

func (d devFile) Stat(f *File) (Stat, error) {
	if d.ino == nil {
		return d.FileOps.Stat(f)
	}
	return inodeStat(d.ino), nil
}

// Mmap forwards to devices that can be mapped. It returns the object to map
// and the offset of the mapping in it.
func (d devFile) Mmap(off, length uint64) (*mm.SharedObject, uint64, error) {
	if m, ok := d.FileOps.(mappable); ok {
		return m.Mmap(off, length)
	}
	return nil, 0, ENODEV
}

type mappable interface {
	Mmap(off, length uint64) (*mm.SharedObject, uint64, error)
}

// Flush forwards a close of a descriptor to devices that want it (binder).
func (d devFile) Flush() {
	if fl, ok := d.FileOps.(flusher); ok {
		fl.Flush()
	}
}

// ---- pipes ----

const pipeBuf = 64 << 10

type pipe struct {
	mu      sync.Mutex
	buf     []byte
	readers int
	writers int
	q       WaitQueue
	id      uint64
	limit   int // F_SETPIPE_SZ; 0: pipeBuf

	// The last write and the run of quick writes before it (coalesce).
	lastWrite    time.Time
	lastWriter   *Thread
	writerBlocks uint64 // the writer's Thread.blocks then
	streak       int
	stopped      bool // the writer did something else since (Thread.stream)
	// A reader that waits for more than there is (coalesce): woken when
	// the buffer has want bytes, or the last writer is gone.
	want     int
	wantDone chan struct{}
}

// Coalescing reads. Each read costs the reader an exit from the guest, and
// a program that writes a line at a time (busybox awk) would have the
// reader take a line or two per read. While the writer streams, writing
// again and again quickly, a reader that asks for more than there is waits
// for more. The writer itself ends the wait as soon as it does anything but
// write to the pipe: another system call (such as reading the answer to
// what it wrote), blocking, writing to another pipe, exiting
// (Thread.stopStream). Only a writer that computes without system calls
// keeps the reader waiting, for streamMax at most: timers are too coarse
// (about a millisecond) for anything shorter.
const (
	streamGap    = 20 * time.Microsecond // between writes of a streak
	streamWrites = 3                     // writes that make one
	streamMax    = time.Millisecond      // the longest a read waits
)

var pipeIDs struct {
	sync.Mutex
	n uint64
}

func newPipe() *pipe {
	pipeIDs.Lock()
	pipeIDs.n++
	id := pipeIDs.n
	pipeIDs.Unlock()
	return &pipe{id: id + 10000}
}

// size is how much the pipe holds, with p.mu held.
func (p *pipe) size() int {
	if p.limit > 0 {
		return p.limit
	}
	return pipeBuf
}

// pipeMaxDefault is /proc/sys/fs/pipe-max-size until written.
const pipeMaxDefault = 1 << 20

// pipeMaxSize is /proc/sys/fs/pipe-max-size: the most that a user without
// CAP_SYS_RESOURCE may give a pipe, also as it is made.
func (k *Kernel) pipeMaxSize() int {
	if v := k.pipeMax.Load(); v > 0 {
		return int(v)
	}
	return pipeMaxDefault
}

// setPipeMaxSize is a write of /proc/sys/fs/pipe-max-size: rounded up to a
// power of 2 of pages, as Linux.
func (k *Kernel) setPipeMaxSize(b []byte) error {
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil || n <= 0 || n > 1<<31 {
		return EINVAL
	}
	size := int64(4096)
	for size < n {
		size *= 2
	}
	k.pipeMax.Store(size)
	return nil
}

// resize is F_SETPIPE_SZ. The size is a power of 2, of a page at least.
func (p *pipe) resize(t *Thread, n int) uint64 {
	size := 4096
	for size < n && size < 1<<31 {
		size *= 2
	}
	if size > 1<<30 {
		return errno(EINVAL)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if size > t.P.k.pipeMaxSize() && size > p.size() && !t.capable(capSysResource) {
		return errno(EPERM)
	}
	if size < len(p.buf) {
		return errno(EBUSY)
	}
	p.limit = size
	p.q.Notify()
	return uint64(size)
}

type pipeEnd struct {
	fileBase
	p     *pipe
	write bool
	ino   *vfs.Inode
}

func (e *pipeEnd) Queue() *WaitQueue { return &e.p.q }

func (e *pipeEnd) Readiness(mask uint32) uint32 {
	p := e.p
	p.mu.Lock()
	defer p.mu.Unlock()
	var r uint32
	if e.write {
		if p.readers == 0 {
			r |= POLLERR
		} else if (len(p.buf)+4095)/4096 < p.size()/4096 {
			// Linux keeps a pipe in pages and reports it writable while
			// one is free: a page read in part is not.
			r |= POLLOUT | POLLWRNORM
		}
	} else {
		if len(p.buf) > 0 {
			r |= POLLIN | POLLRDNORM
		}
		if p.writers == 0 {
			r |= POLLHUP
		}
	}
	return r & (mask | POLLERR | POLLHUP)
}

func (e *pipeEnd) Read(t *Thread, f *File, b []byte) (int, error) {
	if e.write {
		return 0, EBADF
	}
	p := e.p
	// Subscribed only before the first wait: most reads find data.
	var ch chan struct{}
	defer func() {
		if ch != nil {
			p.q.Unsubscribe(ch)
		}
	}()
	coalesced := false
	for {
		p.mu.Lock()
		if len(p.buf) > 0 && len(p.buf) < len(b) && !coalesced && !f.NonBlock() && p.streaming() {
			coalesced = true
			room := p.size()
			p.mu.Unlock()
			if ch != nil {
				p.q.Unsubscribe(ch)
			}
			p.coalesce(t, min(len(b), room))
			if ch != nil {
				p.q.Subscribe(ch)
			}
			continue
		}
		if len(p.buf) > 0 {
			n := copy(b, p.buf)
			p.buf = p.buf[n:]
			if len(p.buf) == 0 {
				p.buf = nil
			}
			p.mu.Unlock()
			p.q.NotifyMask(POLLOUT | POLLWRNORM) // for the writers, as Linux's pipe_read
			return n, nil
		}
		if p.writers == 0 {
			p.mu.Unlock()
			return 0, nil
		}
		p.mu.Unlock()
		if f.NonBlock() {
			return 0, EAGAIN
		}
		if ch == nil {
			ch = make(chan struct{}, 1)
			p.q.Subscribe(ch)
			continue // look again: the data may have come meanwhile
		}
		if err := t.Block(ch, -1); err == EINTR {
			return 0, ERESTARTSYS
		}
	}
}

func (e *pipeEnd) Write(t *Thread, f *File, b []byte) (int, error) {
	if !e.write {
		return 0, EBADF
	}
	p := e.p
	var ch chan struct{} // subscribed before the first wait, as in Read
	defer func() {
		if ch != nil {
			p.q.Unsubscribe(ch)
		}
	}()
	written := 0
	for written < len(b) {
		p.mu.Lock()
		if p.readers == 0 {
			p.mu.Unlock()
			t.signalThread(SigInfo{Signo: SIGPIPE, Code: SI_USER, PID: int32(t.P.PID)})
			if written > 0 {
				return written, nil
			}
			return 0, EPIPE
		}
		space := p.size() - len(p.buf)
		// Writes <= PIPE_BUF are atomic.
		if space > 0 && (len(b)-written > 4096 || space >= len(b)-written) {
			n := min(space, len(b)-written)
			p.buf = append(p.buf, b[written:written+n]...)
			written += n
			p.wrote(t)
			p.mu.Unlock()
			t.stream(p)
			p.q.NotifyMask(POLLIN | POLLRDNORM) // for the readers
			continue
		}
		p.mu.Unlock()
		if f.NonBlock() {
			if written > 0 {
				return written, nil
			}
			return 0, EAGAIN
		}
		if ch == nil {
			ch = make(chan struct{}, 1)
			p.q.Subscribe(ch)
			continue
		}
		if err := t.Block(ch, -1); err == EINTR {
			if written > 0 {
				return written, nil
			}
			return 0, ERESTARTSYS
		}
	}
	return written, nil
}

func (e *pipeEnd) Stat(f *File) (Stat, error) {
	if e.ino != nil {
		return inodeStat(e.ino), nil
	}
	return Stat{Dev: 0xC, Ino: e.p.id, Mode: S_IFIFO | 0o600, Nlink: 1, Blksize: 4096}, nil
}

func (e *pipeEnd) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	const FIONREAD = 0x541B
	if cmd == FIONREAD {
		e.p.mu.Lock()
		n := len(e.p.buf)
		e.p.mu.Unlock()
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(n))
		return 0, t.P.MM.CopyOut(arg, b[:])
	}
	return 0, ENOTTY
}

func (e *pipeEnd) Release() {
	p := e.p
	p.mu.Lock()
	if e.write {
		p.writers--
		p.wake()
	} else {
		p.readers--
	}
	p.mu.Unlock()
	p.q.Notify()
}

// wrote notes a write of t's, with p.mu held.
func (p *pipe) wrote(t *Thread) {
	now := time.Now()
	blocks := t.blocks.Load()
	if p.lastWriter == t && p.writerBlocks == blocks && !p.stopped && now.Sub(p.lastWrite) < streamGap {
		p.streak++
	} else {
		p.streak = 1
	}
	p.lastWrite, p.lastWriter, p.writerBlocks, p.stopped = now, t, blocks, false
	if p.want > 0 && len(p.buf) >= p.want {
		p.wake()
	}
}

// streaming reports whether the last writer is in a streak of writes and
// still running, with p.mu held.
func (p *pipe) streaming() bool {
	w := p.lastWriter
	return p.writers > 0 && p.want == 0 && p.streak >= streamWrites && !p.stopped && w != nil &&
		w.blocks.Load() == p.writerBlocks && !w.exited.Load() && time.Since(p.lastWrite) < streamGap
}

// stream notes that t last wrote to p: when it does something else, it ends
// a coalescing read of p (stopStream).
func (t *Thread) stream(p *pipe) {
	if t.streamPipe != p {
		t.stopStream()
		t.streamPipe = p
	}
}

// stopStream ends the streak of t's writes to its pipe, and a read that
// waits for more of them.
func (t *Thread) stopStream() {
	p := t.streamPipe
	if p == nil {
		return
	}
	t.streamPipe = nil
	p.mu.Lock()
	if p.lastWriter == t {
		p.stopped = true
		p.wake()
	}
	p.mu.Unlock()
}

// wake ends a coalescing read's wait, with p.mu held.
func (p *pipe) wake() {
	if p.wantDone != nil {
		select {
		case p.wantDone <- struct{}{}:
		default:
		}
	}
}

// coalesce waits until the pipe has want bytes, or the writer stops
// streaming, or streamMax has passed, or a signal comes: the read returns
// what there is then.
func (p *pipe) coalesce(t *Thread, want int) {
	end := time.Now().Add(streamMax)
	done := make(chan struct{}, 1)
	p.mu.Lock()
	p.want, p.wantDone = want, done
	for len(p.buf) < want && p.writers > 0 && !p.stopped {
		w := p.lastWriter
		if w == nil || w.blocks.Load() != p.writerBlocks || w.exited.Load() {
			break
		}
		wait := time.Until(end)
		if wait <= 0 {
			break
		}
		p.mu.Unlock()
		err := t.Block(done, wait)
		p.mu.Lock()
		if err == EINTR {
			break
		}
	}
	p.want, p.wantDone = 0, nil
	p.mu.Unlock()
}

func newPipeFiles() (*File, *File) {
	p := newPipe()
	p.readers, p.writers = 1, 1
	r := NewFile(&pipeEnd{p: p}, nil, O_RDONLY, "pipe:["+itoa(int(p.id))+"]")
	w := NewFile(&pipeEnd{p: p, write: true}, nil, O_WRONLY, "pipe:["+itoa(int(p.id))+"]")
	return r, w
}

// openFifo opens a named pipe.
func openFifo(t *Thread, ino *vfs.Inode, flags int, path string) (*File, error) {
	k := t.P.k
	k.mu.Lock()
	p, _ := ino.Pipe.(*pipe)
	if p == nil {
		p = newPipe()
		ino.Pipe = p
	}
	k.mu.Unlock()
	acc := flags & O_ACCMODE
	p.mu.Lock()
	switch acc {
	case O_RDONLY:
		p.readers++
	case O_WRONLY:
		p.writers++
	default:
		p.readers++
		p.writers++
	}
	p.mu.Unlock()
	p.q.Notify()
	// Block until the other side opens (unless nonblocking or O_RDWR).
	if acc != O_RDWR && flags&O_NONBLOCK == 0 {
		ch := make(chan struct{}, 1)
		p.q.Subscribe(ch)
		defer p.q.Unsubscribe(ch)
		for {
			p.mu.Lock()
			ok := (acc == O_RDONLY && p.writers > 0) || (acc == O_WRONLY && p.readers > 0)
			p.mu.Unlock()
			if ok {
				break
			}
			if err := t.Block(ch, -1); err == EINTR {
				p.mu.Lock()
				if acc == O_RDONLY {
					p.readers--
				} else {
					p.writers--
				}
				p.mu.Unlock()
				return nil, ERESTARTSYS
			}
		}
	} else if acc == O_WRONLY && flags&O_NONBLOCK != 0 {
		p.mu.Lock()
		if p.readers == 0 {
			p.writers--
			p.mu.Unlock()
			return nil, ENXIO
		}
		p.mu.Unlock()
	}
	if acc == O_RDWR {
		// Model O_RDWR as a reader end that also holds a writer reference.
		return NewFile(&rdwrFifo{pipeEnd{p: p, ino: ino}}, ino, flags, path), nil
	}
	return NewFile(&pipeEnd{p: p, write: acc == O_WRONLY, ino: ino}, ino, flags, path), nil
}

type rdwrFifo struct{ pipeEnd }

func (r *rdwrFifo) Write(t *Thread, f *File, b []byte) (int, error) {
	w := pipeEnd{p: r.p, write: true}
	return w.Write(t, f, b)
}

func (r *rdwrFifo) Release() {
	r.p.mu.Lock()
	r.p.readers--
	r.p.writers--
	r.p.mu.Unlock()
	r.p.q.Notify()
}
