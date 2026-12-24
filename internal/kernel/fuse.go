package kernel

// FUSE: /dev/fuse and the file systems that programs serve on it (mount -t
// fuse). A request is a message that the daemon reads from the device; it
// answers by writing a reply with the request's unique number, and the
// thread that asked goes on. This is the protocol of Linux, 7.31, without
// what lives in Linux's page cache (writeback caching, splice moves) and
// without passthrough or FUSE-BPF: Android's MediaProvider, which serves
// /storage/emulated, asks for those and does without them when the kernel
// has none.
//
// What the kernel has of the file system is a cache of what the daemon
// said (fusefs.go): the entries of directories and the attributes of files,
// for as long as it said they hold, unless it tells otherwise (notify).

import (
	"encoding/binary"
	"sync"
	"time"
	"weak"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// The misc device of FUSE: 10:229.
const fuseMinor = 229

// Opcodes.
const (
	fuseLookup      = 1
	fuseForget      = 2
	fuseGetattr     = 3
	fuseSetattr     = 4
	fuseReadlink    = 5
	fuseSymlink     = 6
	fuseMknod       = 8
	fuseMkdir       = 9
	fuseUnlink      = 10
	fuseRmdir       = 11
	fuseRename      = 12
	fuseLink        = 13
	fuseOpen        = 14
	fuseRead        = 15
	fuseWrite       = 16
	fuseStatfs      = 17
	fuseRelease     = 18
	fuseFsync       = 20
	fuseSetxattr    = 21
	fuseGetxattr    = 22
	fuseListxattr   = 23
	fuseRemovexattr = 24
	fuseFlush       = 25
	fuseInit        = 26
	fuseOpendir     = 27
	fuseReaddir     = 28
	fuseReleasedir  = 29
	fuseFsyncdir    = 30
	fuseAccess      = 34
	fuseCreate      = 35
	fuseInterrupt   = 36
	fuseNotifyReply = 41
	fuseFallocate   = 43
	fuseRename2     = 45
	fuseLseek       = 46
)

// Notifications, the error field of a message with unique 0.
const (
	fuseNotifyPoll       = 1
	fuseNotifyInvalInode = 2
	fuseNotifyInvalEntry = 3
	fuseNotifyStore      = 4
	fuseNotifyRetrieve   = 5
	fuseNotifyDelete     = 6
)

// INIT flags.
const (
	fuseAsyncRead        = 1 << 0
	fuseAtomicOTrunc     = 1 << 3
	fuseExportSupport    = 1 << 4
	fuseBigWrites        = 1 << 5
	fuseNoOpenSupport    = 1 << 17
	fuseParallelDirops   = 1 << 18
	fuseMaxPages         = 1 << 22
	fuseNoOpendirSupport = 1 << 24

	// fuseFlags is what the kernel can do. Not FUSE_POSIX_LOCKS and
	// FUSE_FLOCK_LOCKS: locks are the kernel's own; not FUSE_DONT_MASK: the
	// umask is applied here; not FUSE_DO_READDIRPLUS, FUSE_WRITEBACK_CACHE
	// and FUSE_AUTO_INVAL_DATA, which are about Linux's caches; and not bit
	// 31, which Android's FUSE (before 7.36) has for FUSE_PASSTHROUGH.
	fuseFlags = fuseAsyncRead | fuseAtomicOTrunc | fuseExportSupport | fuseBigWrites |
		fuseNoOpenSupport | fuseParallelDirops | fuseMaxPages | fuseNoOpendirSupport
)

const (
	fuseMajor        = 7
	fuseMinorVersion = 31
	fuseInHeader     = 40
	fuseOutHeader    = 16
	fuseRootID       = 1
	// fuseMinRead is the least a daemon may read the device with.
	fuseMinRead = 8192
	// fuseMaxMessage is the longest request: a write of max_write (at most
	// 256 pages) and its headers.
	fuseMaxMessage = 256*4096 + 4096
	// fuseDevClone is FUSE_DEV_IOC_CLONE, _IOR(229, 0, uint32_t): a device
	// file of a daemon's thread of its own, on the connection of another.
	fuseDevClone = 0x8004e500
)

// fuseReq is a request, from when it is made until it is answered.
type fuseReq struct {
	unique uint64
	msg    []byte // the message the daemon reads
	reply  bool   // FORGET and NOTIFY_REPLY have none
	done   chan struct{}
	// Under the connection's lock:
	sent        bool // read by the daemon
	finished    bool
	interrupted bool // a signal came while it waited
	out         []byte
	err         error
}

// fuseConn is a connection: a mounted FUSE file system and the device files
// of its daemon.
type fuseConn struct {
	k    *Kernel
	fs   *vfs.FS
	root *vfs.Inode
	// ns is the mount namespace it was mounted in, nil: that of all. Its
	// unmount there ends the connection.
	ns *vfs.Mounts

	// Options of the mount.
	userID, groupID uint32
	defaultPerms    bool
	allowOther      bool
	maxReadOpt      uint32 // max_read=; 0: none

	q  WaitQueue // the daemon's readers
	mu sync.Mutex
	// connected is cleared when the connection is aborted: unmounted, or
	// the daemon closed the device.
	connected bool
	devs      int // the device files of the daemon
	next      uint64
	pending   []*fuseReq          // to be read
	intrs     []*fuseReq          // whose INTERRUPT is to be read
	sent      map[uint64]*fuseReq // read, to be answered
	initDone  chan struct{}       // closed when INIT is answered or the connection ends
	initErr   error

	// From INIT.
	minor        uint32
	flags        uint32
	maxWrite     uint32
	maxPages     uint32
	atomicOTrunc bool

	// The operations that the daemon answered ENOSYS: they are not asked
	// again.
	no map[uint32]bool

	nodes fuseNodes
}

// fuseDev is an open /dev/fuse; conn is set by the mount that names it
// (fd=) or by FUSE_DEV_IOC_CLONE.
type fuseDev struct {
	fileBase
	k    *Kernel
	mu   sync.Mutex
	conn *fuseConn
}

func (k *Kernel) setupFuse(dev *vfs.Inode) {
	n := vfs.NewInode(dev.FS, S_IFCHR|0o666)
	n.Rdev = vfs.Mkdev(10, fuseMinor)
	dev.SetChild("fuse", n)
}

// hasFuse reports whether programs can serve file systems: those of
// Android, and privileged containers.
func (k *Kernel) hasFuse() bool { return k.Android || k.Privileged }

func (d *fuseDev) connection() *fuseConn {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.conn
}

// fuseDevOf is the /dev/fuse of f, or nil.
func fuseDevOf(f *File) *fuseDev {
	if o, ok := f.Ops.(devFile); ok {
		d, _ := o.FileOps.(*fuseDev)
		return d
	}
	return nil
}

// bind makes d a device file of c. It fails with EINVAL if d has one.
func (d *fuseDev) bind(c *fuseConn) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.conn != nil {
		return EINVAL
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.connected {
		return EINVAL
	}
	d.conn = c
	c.devs++
	return nil
}

// Release ends the connection with the daemon's last device file: what is
// asked of it fails with ENOTCONN from then on.
func (d *fuseDev) Release() {
	c := d.connection()
	if c == nil {
		return
	}
	c.mu.Lock()
	c.devs--
	last := c.devs == 0
	c.mu.Unlock()
	if last {
		c.abort()
	}
}

func (d *fuseDev) Queue() *WaitQueue {
	if c := d.connection(); c != nil {
		return &c.q
	}
	return nil
}

func (d *fuseDev) Readiness(mask uint32) uint32 {
	c := d.connection()
	if c == nil {
		return mask & POLLOUT
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.connected {
		return mask&(POLLIN|POLLOUT) | POLLERR
	}
	r := uint32(POLLOUT)
	if len(c.pending) > 0 || len(c.intrs) > 0 {
		r |= POLLIN
	}
	return mask & r
}

func (d *fuseDev) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	if cmd != fuseDevClone {
		// FUSE_DEV_IOC_PASSTHROUGH_OPEN and the rest: there is no
		// passthrough, and MediaProvider reads through FUSE.
		return 0, ENOTTY
	}
	var b [4]byte
	if err := t.P.MM.CopyIn(arg, b[:]); err != nil {
		return 0, EFAULT
	}
	of, err := t.getFile(int(int32(binary.LittleEndian.Uint32(b[:]))))
	if err != nil {
		return 0, err
	}
	defer of.DecRef()
	od := fuseDevOf(of)
	if od == nil || od.connection() == nil {
		return 0, EINVAL
	}
	return 0, d.bind(od.connection())
}

// Read gives the daemon the next request: interrupts first, as Linux.
func (d *fuseDev) Read(t *Thread, f *File, p []byte) (int, error) { return d.read(t, f, p, len(p)) }

// read is Read into p of a read of asked bytes: splice reads into a pipe of
// less room than it asks (libfuse asks for its buffer, max_write and a
// header, of a pipe of 1 MiB), and Linux checks what is asked, as here; a
// request that does not fit into p fails with EIO.
func (d *fuseDev) read(t *Thread, f *File, p []byte, asked int) (int, error) {
	c := d.connection()
	if c == nil {
		return 0, EPERM
	}
	ch := make(chan struct{}, 1)
	c.q.Subscribe(ch)
	defer c.q.Unsubscribe(ch)
	for {
		c.mu.Lock()
		if asked < max(fuseMinRead, fuseInHeader+40+int(c.maxWrite)) {
			c.mu.Unlock()
			return 0, EINVAL
		}
		if !c.connected {
			c.mu.Unlock()
			return 0, ENODEV
		}
		if msg := c.take(len(p)); msg != nil {
			n := copy(p, msg)
			c.mu.Unlock()
			return n, nil
		}
		c.mu.Unlock()
		if f.NonBlock() {
			return 0, EAGAIN
		}
		if err := t.Block(ch, -1); err == EINTR {
			return 0, ERESTARTSYS
		}
	}
}

// take returns the next message to read, or nil; c.mu is held. A request
// that does not fit into room fails with EIO, as in Linux.
func (c *fuseConn) take(room int) []byte {
	for len(c.intrs) > 0 {
		r := c.intrs[0]
		c.intrs = c.intrs[1:]
		if r.finished || !r.sent {
			continue
		}
		var b fuseBuf
		b = b.u32(fuseInHeader + 8).u32(fuseInterrupt).u64(r.unique | 1).u64(0)
		b = b.u32(0).u32(0).u32(0).u32(0).u64(r.unique)
		return b
	}
	for len(c.pending) > 0 {
		r := c.pending[0]
		c.pending[0] = nil
		c.pending = c.pending[1:]
		if len(r.msg) > room {
			c.finish(r, nil, EIO)
			continue
		}
		r.sent = true
		if !r.reply {
			r.finished = true
			close(r.done)
		} else {
			c.sent[r.unique] = r
			if r.interrupted && !c.no[fuseInterrupt] {
				c.intrs = append(c.intrs, r)
			}
		}
		return r.msg
	}
	return nil
}

// finish ends r with out or err; c.mu is held.
func (c *fuseConn) finish(r *fuseReq, out []byte, err error) {
	if r.finished {
		return
	}
	r.finished = true
	r.out, r.err = out, err
	close(r.done)
}

// Write takes a reply or a notification of the daemon.
func (d *fuseDev) Write(t *Thread, f *File, p []byte) (int, error) {
	c := d.connection()
	if c == nil {
		return 0, EPERM
	}
	le := binary.LittleEndian
	if len(p) < fuseOutHeader || int(le.Uint32(p)) != len(p) {
		return 0, EINVAL
	}
	code := int32(le.Uint32(p[4:]))
	unique := le.Uint64(p[8:])
	body := p[fuseOutHeader:]
	if unique == 0 {
		if err := c.notify(int(code), body); err != nil {
			return 0, err
		}
		return len(p), nil
	}
	if code > 0 || code <= -1000 {
		return 0, EINVAL
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.connected {
		return 0, ENOENT
	}
	if unique&1 != 0 { // of an INTERRUPT
		if r := c.sent[unique&^1]; r != nil {
			switch Errno(-code) {
			case EAGAIN: // not yet there: again
				c.intrs = append(c.intrs, r)
				c.q.NotifyMask(POLLIN)
			case ENOSYS:
				c.no[fuseInterrupt] = true
			}
		}
		return len(p), nil
	}
	r := c.sent[unique]
	if r == nil {
		return 0, ENOENT
	}
	delete(c.sent, unique)
	if code != 0 {
		if len(body) != 0 {
			c.finish(r, nil, EIO)
			return 0, EINVAL
		}
		c.finish(r, nil, Errno(-code))
		return len(p), nil
	}
	c.finish(r, append([]byte(nil), body...), nil)
	return len(p), nil
}

// newFuseConn makes the connection of a mount, and asks the daemon for
// INIT. Requests wait for its answer.
func (k *Kernel) newFuseConn() *fuseConn {
	c := &fuseConn{
		k: k, connected: true, next: 2, sent: map[uint64]*fuseReq{},
		initDone: make(chan struct{}), no: map[uint32]bool{},
		maxWrite: 4096, maxPages: 32,
	}
	c.nodes.m = map[uint64]weak.Pointer[vfs.Inode]{}
	return c
}

func (c *fuseConn) init() {
	var b fuseBuf
	b = b.u32(fuseMajor).u32(fuseMinorVersion).u32(128 << 10).u32(fuseFlags)
	r, err := c.send(nil, fuseInit, 0, b, true)
	if err != nil {
		return
	}
	go func() {
		<-r.done
		c.gotInit(r.out, r.err)
	}()
}

func (c *fuseConn) gotInit(out []byte, err error) {
	le := binary.LittleEndian
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case <-c.initDone:
		return // aborted
	default:
	}
	switch {
	case err != nil:
		c.initErr = ECONNREFUSED
	case len(out) < 8 || le.Uint32(out) != fuseMajor:
		c.initErr = ECONNREFUSED
	default:
		c.minor = le.Uint32(out[4:])
		if len(out) >= 24 {
			c.flags = le.Uint32(out[12:]) & fuseFlags
			c.maxWrite = max(4096, le.Uint32(out[20:]))
		}
		if len(out) >= 32 && c.flags&fuseMaxPages != 0 {
			c.maxPages = min(256, max(1, uint32(le.Uint16(out[28:]))))
		}
		c.maxWrite = min(c.maxWrite, c.maxPages*4096)
		c.atomicOTrunc = c.flags&fuseAtomicOTrunc != 0
	}
	close(c.initDone)
}

// abort ends the connection: what waits for an answer gets ENOTCONN, the
// daemon's reads ENODEV.
func (c *fuseConn) abort() {
	c.mu.Lock()
	if !c.connected {
		c.mu.Unlock()
		return
	}
	c.connected = false
	for _, r := range c.pending {
		c.finish(r, nil, ENOTCONN)
	}
	for _, r := range c.sent {
		c.finish(r, nil, ENOTCONN)
	}
	c.pending, c.intrs, c.sent = nil, nil, map[uint64]*fuseReq{}
	select {
	case <-c.initDone:
	default:
		c.initErr = ENOTCONN
		close(c.initDone)
	}
	c.mu.Unlock()
	c.q.Notify()
}

// fuseCreds are what a request tells of who asks: the file system user and
// group, and the thread. The kernel itself (nil) is root.
func fuseCreds(t *Thread) (uid, gid, pid uint32) {
	if t == nil {
		return 0, 0, 0
	}
	cr := t.fsCreds()
	return cr.FSUID, cr.FSGID, uint32(t.TID)
}

// send queues a request.
func (c *fuseConn) send(t *Thread, op uint32, nodeid uint64, body []byte, reply bool) (*fuseReq, error) {
	return c.sendAs(0, t, op, nodeid, body, reply)
}

// sendAs is send with the unique number of the request; 0: the next.
func (c *fuseConn) sendAs(unique uint64, t *Thread, op uint32, nodeid uint64, body []byte, reply bool) (*fuseReq, error) {
	uid, gid, pid := fuseCreds(t)
	var b fuseBuf
	b = make(fuseBuf, 0, fuseInHeader+len(body))
	b = b.u32(uint32(fuseInHeader + len(body))).u32(op).u64(0).u64(nodeid)
	b = b.u32(uid).u32(gid).u32(pid).u32(0)
	b = append(b, body...)
	r := &fuseReq{msg: b, reply: reply, done: make(chan struct{})}
	c.mu.Lock()
	if !c.connected {
		c.mu.Unlock()
		return nil, ENOTCONN
	}
	r.unique = unique
	if unique == 0 {
		r.unique = c.next
		c.next += 2 // odd ones are of interrupts
	}
	binary.LittleEndian.PutUint64(b[8:], r.unique)
	c.pending = append(c.pending, r)
	c.mu.Unlock()
	c.q.NotifyMask(POLLIN)
	return r, nil
}

// waitInit waits for the answer to INIT.
func (c *fuseConn) waitInit(t *Thread) error {
	select {
	case <-c.initDone:
	default:
		if t == nil {
			<-c.initDone
		} else if !t.fuseWait(c.initDone) {
			return EINTR
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.initErr
}

// allows reports whether t may use the file system: without allow_other,
// only its owner.
func (c *fuseConn) allows(t *Thread) bool {
	if t == nil || c.allowOther {
		return true
	}
	cr := t.fsCreds()
	return cr.FSUID == c.userID && cr.EUID == c.userID && cr.SUID == c.userID && cr.UID == c.userID &&
		cr.FSGID == c.groupID && cr.EGID == c.groupID && cr.SGID == c.groupID && cr.GID == c.groupID
}

// call asks the daemon and waits for the answer, which is the body of the
// reply. Operations that it answered ENOSYS once are not asked again.
func (c *fuseConn) call(t *Thread, op uint32, nodeid uint64, body []byte) ([]byte, error) {
	if err := c.waitInit(t); err != nil {
		return nil, err
	}
	if !c.allows(t) {
		return nil, EACCES
	}
	if c.noOp(op) {
		return nil, ENOSYS
	}
	r, err := c.send(t, op, nodeid, body, true)
	if err != nil {
		return nil, err
	}
	out, err := c.wait(t, r)
	if err == ENOSYS {
		c.mu.Lock()
		c.no[op] = true
		c.mu.Unlock()
	}
	return out, err
}

// cast sends a request without waiting for its answer, which is taken and
// dropped.
func (c *fuseConn) cast(op uint32, nodeid uint64, body []byte) {
	if c.waitInit(nil) == nil {
		c.send(nil, op, nodeid, body, true)
	}
}

func (c *fuseConn) noOp(op uint32) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.no[op]
}

// wait waits for the answer to r. A signal does not end the wait, as in
// Linux: the daemon is told with INTERRUPT, and the request ends when it
// answers, with EINTR if it did stop. Only a thread that is killed stops
// waiting; a request not yet read is then taken back.
func (c *fuseConn) wait(t *Thread, r *fuseReq) ([]byte, error) {
	if t == nil {
		<-r.done
		return r.out, r.err
	}
	for {
		err := t.Block(r.done, -1)
		select {
		case <-r.done:
			return r.out, r.err
		default:
		}
		if err == EINTR {
			break
		}
	}
	c.mu.Lock()
	if !r.finished && !r.interrupted {
		r.interrupted = true
		if r.sent && !c.no[fuseInterrupt] {
			c.intrs = append(c.intrs, r)
			c.mu.Unlock()
			c.q.NotifyMask(POLLIN)
			c.mu.Lock()
		}
	}
	c.mu.Unlock()
	if !t.fuseWait(r.done) {
		c.mu.Lock()
		if !r.sent {
			for i, p := range c.pending {
				if p == r {
					c.pending = append(c.pending[:i:i], c.pending[i+1:]...)
					break
				}
			}
			c.finish(r, nil, EINTR)
		}
		c.mu.Unlock()
		return nil, EINTR
	}
	return r.out, r.err
}

// fuseWait waits for ch without signals, lending the thread's VP meanwhile.
// It returns false if the thread is killed first.
func (t *Thread) fuseWait(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
	}
	if t.kill.Load() {
		return false
	}
	want := t.P.k.M.VPWanted()
	defer t.cpu.enter(t.cpu.enter(cpuIdle))
	for {
		select {
		case <-ch:
			t.unpark(nil)
			return true
		case <-want:
			want = nil
			if err := t.vcpu.Park(); err != nil {
				t.fatal(err)
				return false
			}
		case <-t.wake:
			if t.kill.Load() {
				t.unpark(nil)
				return false
			}
			if t.P.k.fz.requested() {
				t.freezePoint(freezeSyscall, nil)
			}
		}
	}
}

// notify takes a notification of the daemon.
func (c *fuseConn) notify(code int, b []byte) error {
	le := binary.LittleEndian
	name := func(off int) (string, bool) {
		if len(b) < off {
			return "", false
		}
		n := int(le.Uint32(b[off-8:]))
		if n > 255 || len(b) != off+n+1 || b[off+n] != 0 {
			return "", false
		}
		return string(b[off : off+n]), true
	}
	switch code {
	case fuseNotifyPoll:
		return nil // no FUSE_POLL is asked
	case fuseNotifyInvalInode:
		if len(b) != 24 {
			return EINVAL
		}
		return c.invalInode(le.Uint64(b))
	case fuseNotifyInvalEntry:
		s, ok := name(16)
		if !ok {
			return EINVAL
		}
		return c.invalEntry(le.Uint64(b), s, 0)
	case fuseNotifyDelete:
		s, ok := name(24)
		if !ok {
			return EINVAL
		}
		return c.invalEntry(le.Uint64(b), s, le.Uint64(b[8:]))
	case fuseNotifyStore:
		// Data for Linux's page cache; there is none, but the file may
		// have grown.
		if len(b) < 24 || len(b)-24 != int(le.Uint32(b[16:])) {
			return EINVAL
		}
		n := c.inode(le.Uint64(b))
		if n == nil {
			return ENOENT
		}
		fuseNodeOf(n).grow(int64(le.Uint64(b[8:])) + int64(len(b)-24))
		return nil
	case fuseNotifyRetrieve:
		// There is nothing cached to give back: an empty NOTIFY_REPLY.
		if len(b) != 32 {
			return EINVAL
		}
		var in fuseBuf
		in = in.u64(0).u64(le.Uint64(b[16:])).u32(0).u32(0).u64(0).u64(0)
		_, err := c.sendAs(le.Uint64(b), nil, fuseNotifyReply, le.Uint64(b[8:]), in, false)
		return err
	}
	return EINVAL
}

// fuseBuf builds the arguments of requests.
type fuseBuf []byte

func (b fuseBuf) u32(v uint32) fuseBuf { return binary.LittleEndian.AppendUint32(b, v) }
func (b fuseBuf) u64(v uint64) fuseBuf { return binary.LittleEndian.AppendUint64(b, v) }

// str appends a name and its NUL.
func (b fuseBuf) str(s string) fuseBuf { return append(append(b, s...), 0) }

// fuseUntil is when a validity of the daemon (seconds and nanoseconds from
// now) ends. MediaProvider says the largest double: for ever.
func fuseUntil(sec uint64, nsec uint32) time.Time {
	if sec > 1<<32 {
		sec = 1 << 32
	}
	if sec == 0 && nsec == 0 {
		return time.Time{}
	}
	return time.Now().Add(time.Duration(sec)*time.Second + time.Duration(nsec))
}
