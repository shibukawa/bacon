package kernel

import (
	"cmp"
	"encoding/binary"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// pollBackstop is the longest that poll, select and epoll_wait wait without
// looking again whether a file is ready. Each file whose readiness changes
// notifies its queue when it does (files without one, regular files, are
// always ready), so this is only for a change that would not: it would come
// late rather than never. It was 250 ms (epoll) and 500 ms (poll): threads
// that wait for nothing woke 2 to 4 times a second, each time with a timer
// and a look at every file. A run of the tests that logged each wakeup by
// it that found a file ready found none.
const pollBackstop = 5 * time.Second

// waitReady blocks until check() returns true, any of the files' queues fire,
// a signal arrives, or the timeout expires. Returns EINTR/ETIMEDOUT/nil.
func (t *Thread) waitReady(files []*File, timeout time.Duration, check func() bool) error {
	ch := make(chan struct{}, 1)
	for _, f := range files {
		if q := f.Ops.Queue(); q != nil {
			q.Subscribe(ch)
			defer q.Unsubscribe(ch)
		}
	}
	dl := t.waitUntil(timeout)
	for {
		if check() {
			return nil
		}
		rem := dl.remaining()
		if rem == 0 {
			return ETIMEDOUT
		}
		if rem < 0 || rem > pollBackstop {
			rem = pollBackstop
		}
		if err := t.Block(ch, rem); err == EINTR {
			// As Linux's do_poll: a file that became ready with the
			// signal (a pidfd and the SIGCHLD of the same exit) is
			// reported, the signal waits.
			if check() {
				return nil
			}
			return EINTR
		}
	}
}

func (t *Thread) withSigmask(maskAddr uint64) error {
	if maskAddr == 0 {
		return nil
	}
	var b [8]byte
	if err := t.P.MM.CopyIn(maskAddr, b[:]); err != nil {
		return EFAULT
	}
	t.savedMask = t.sigmask.Load()
	t.hasSaved = true
	t.sigmask.Store(binary.LittleEndian.Uint64(b[:]) &^ unblockable)
	return nil
}

func (t *Thread) sysPpoll(fdsAddr, nfds, tsp, sigmask uint64) uint64 {
	timeout, err := t.readTimeout(tsp)
	if err != nil {
		return errno(err)
	}
	return t.ppoll(fdsAddr, nfds, timeout, sigmask)
}

// ppoll waits on a pollfd array; timeout < 0 means forever.
func (t *Thread) ppoll(fdsAddr, nfds uint64, timeout time.Duration, sigmask uint64) uint64 {
	if nfds > 1<<20 {
		return errno(EINVAL)
	}
	var err error
	buf := make([]byte, 8*nfds)
	if err := t.P.MM.CopyIn(fdsAddr, buf); err != nil {
		return errno(EFAULT)
	}
	if err := t.withSigmask(sigmask); err != nil {
		return errno(err)
	}
	defer t.restoreSavedMask()
	type ent struct {
		f      *File
		events uint32
	}
	ents := make([]ent, nfds)
	var files []*File
	for i := range ents {
		fd := int(int32(binary.LittleEndian.Uint32(buf[8*i:])))
		ents[i].events = uint32(binary.LittleEndian.Uint16(buf[8*i+4:]))
		if fd < 0 {
			continue
		}
		if f, err := t.getFile(fd); err == nil {
			ents[i].f = f
			files = append(files, f)
		}
	}
	defer func() {
		for _, f := range files {
			f.DecRef()
		}
	}()
	ready := 0
	check := func() bool {
		ready = 0
		for i, e := range ents {
			fd := int(int32(binary.LittleEndian.Uint32(buf[8*i:])))
			var rev uint32
			if fd >= 0 {
				if e.f == nil {
					rev = POLLNVAL
				} else {
					rev = e.f.Ops.Readiness(e.events | POLLERR | POLLHUP)
				}
			}
			binary.LittleEndian.PutUint16(buf[8*i+6:], uint16(rev))
			if rev != 0 {
				ready++
			}
		}
		return ready > 0
	}
	err = t.waitReady(files, timeout, check)
	if err == EINTR {
		return errno(ERESTARTNOHAND)
	}
	if err := t.P.MM.CopyOut(fdsAddr, buf); err != nil {
		return errno(EFAULT)
	}
	return uint64(ready)
}

func (t *Thread) sysPselect(nfds int, rfds, wfds, efds, tsp, sigdata uint64) uint64 {
	timeout, err := t.readTimeout(tsp)
	if err != nil {
		return errno(err)
	}
	return t.pselect(nfds, rfds, wfds, efds, timeout, sigdata)
}

// pselect implements select over fd_sets; timeout < 0 means forever.
func (t *Thread) pselect(nfds int, rfds, wfds, efds uint64, timeout time.Duration, sigdata uint64) uint64 {
	if nfds < 0 || nfds > 1<<16 {
		return errno(EINVAL)
	}
	if sigdata != 0 {
		var b [16]byte
		if err := t.P.MM.CopyIn(sigdata, b[:]); err != nil {
			return errno(EFAULT)
		}
		if m := binary.LittleEndian.Uint64(b[:]); m != 0 {
			if err := t.withSigmask(m); err != nil {
				return errno(err)
			}
			defer t.restoreSavedMask()
		}
	}
	words := (nfds + 63) / 64
	read := func(addr uint64) []uint64 {
		if addr == 0 {
			return nil
		}
		b := make([]byte, 8*words)
		t.P.MM.CopyIn(addr, b)
		s := make([]uint64, words)
		for i := range s {
			s[i] = binary.LittleEndian.Uint64(b[8*i:])
		}
		return s
	}
	in := [3][]uint64{read(rfds), read(wfds), read(efds)}
	out := [3][]uint64{make([]uint64, words), make([]uint64, words), make([]uint64, words)}
	filesByFD := map[int]*File{}
	var files []*File
	for fd := 0; fd < nfds; fd++ {
		for k := 0; k < 3; k++ {
			if in[k] != nil && in[k][fd/64]&(1<<(fd%64)) != 0 {
				if _, ok := filesByFD[fd]; !ok {
					f, err := t.getFile(fd)
					if err != nil {
						for _, f := range files {
							f.DecRef()
						}
						return errno(EBADF)
					}
					filesByFD[fd] = f
					files = append(files, f)
				}
			}
		}
	}
	defer func() {
		for _, f := range files {
			f.DecRef()
		}
	}()
	count := 0
	check := func() bool {
		count = 0
		for k := range out {
			clear(out[k])
		}
		for fd, f := range filesByFD {
			r := f.Ops.Readiness(POLLIN | POLLOUT | POLLPRI | POLLERR | POLLHUP)
			bit := uint64(1) << (fd % 64)
			if in[0] != nil && in[0][fd/64]&bit != 0 && r&(POLLIN|POLLHUP|POLLERR) != 0 {
				out[0][fd/64] |= bit
				count++
			}
			if in[1] != nil && in[1][fd/64]&bit != 0 && r&(POLLOUT|POLLERR) != 0 {
				out[1][fd/64] |= bit
				count++
			}
			if in[2] != nil && in[2][fd/64]&bit != 0 && r&POLLPRI != 0 {
				out[2][fd/64] |= bit
				count++
			}
		}
		return count > 0
	}
	if err := t.waitReady(files, timeout, check); err == EINTR {
		return errno(ERESTARTNOHAND)
	}
	for k, addr := range []uint64{rfds, wfds, efds} {
		if addr == 0 {
			continue
		}
		b := make([]byte, 8*words)
		for i, w := range out[k] {
			binary.LittleEndian.PutUint64(b[8*i:], w)
		}
		t.P.MM.CopyOut(addr, b)
	}
	return uint64(count)
}

// ---- epoll ----

const (
	EPOLLIN        = 0x001
	EPOLLOUT       = 0x004
	EPOLLERR       = 0x008
	EPOLLHUP       = 0x010
	EPOLLRDHUP     = 0x2000
	EPOLLEXCLUSIVE = 1 << 28
	EPOLLWAKEUP    = 1 << 29
	EPOLLONESHOT   = 1 << 30
	EPOLLET        = 1 << 31

	EPOLL_CTL_ADD = 1
	EPOLL_CTL_DEL = 2
	EPOLL_CTL_MOD = 3
)

type epollItem struct {
	f        *File
	fd       int
	events   uint32
	data     uint64
	disabled bool
	lastRev  uint32 // for edge-triggered emulation
	ch       chan struct{}
	done     chan struct{} // closed when the item is removed
	relay    chan struct{} // forward's subscription to the file's queue
	// seq orders the ready items: one reported goes to the end, so that
	// epoll_wait with fewer events than are ready takes them in turn.
	seq uint64
}

// mask is the events whose wakeups concern the item.
func (it *epollItem) mask() uint32 {
	return it.events&^(EPOLLET|EPOLLONESHOT|EPOLLWAKEUP|EPOLLEXCLUSIVE) | EPOLLERR | EPOLLHUP
}

// remove detaches an item that was deleted from its epoll. Called with the
// epoll's mu held.
func (it *epollItem) remove() {
	it.disabled = true
	if q := it.f.Ops.Queue(); q != nil {
		q.Unsubscribe(it.ch)
		if it.relay != nil {
			q.Unsubscribe(it.relay)
		}
	}
	close(it.done)
}

type epollFile struct {
	fileBase
	mu    sync.Mutex
	items map[*File]map[int]*epollItem
	q     WaitQueue
	kick  chan struct{} // fires when any watched file changes
	// self is the file of the instance, set by epoll_ctl on it: to find the
	// instances that watch this one (File.watchers) for the nesting limit.
	self *File
	// waiters counts the threads in epoll_wait on it, for EPOLLEXCLUSIVE.
	waiters atomic.Int32
	seq     uint64 // the last epollItem.seq; under mu
}

func (e *epollFile) waiting() bool { return e.waiters.Load() > 0 }

func (e *epollFile) Queue() *WaitQueue { return &e.q }

// epollMaxNests is how many instances may be nested below the outermost, as
// EP_MAX_NESTS in Linux: a chain of 5.
const epollMaxNests = 4

// epollChildren returns the instances that e watches.
func (e *epollFile) epollChildren() []*epollFile {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []*epollFile
	for f := range e.items {
		if c, ok := f.Ops.(*epollFile); ok {
			out = append(out, c)
		}
	}
	return out
}

// epollDepthDown is the longest chain of instances from e down, e included;
// found is set if target is in it. Each lock is taken alone, as epoll_ctl on
// other instances may run at the same time: a race only blurs the count.
func epollDepthDown(e, target *epollFile, level int, found *bool) int {
	if e == target {
		*found = true
	}
	if level > epollMaxNests+1 {
		return level
	}
	d := 1
	for _, c := range e.epollChildren() {
		d = max(d, 1+epollDepthDown(c, target, level+1, found))
	}
	return d
}

// epollDepthUp is the longest chain of instances that watch e, e included.
func epollDepthUp(e *epollFile, level int) int {
	if e.self == nil || level > epollMaxNests+1 {
		return 1
	}
	e.self.watchMu.Lock()
	var ws []*epollFile
	for w := range e.self.watchers {
		ws = append(ws, w)
	}
	e.self.watchMu.Unlock()
	d := 1
	for _, w := range ws {
		d = max(d, 1+epollDepthUp(w, level+1))
	}
	return d
}

// noPoll reports files that Linux has no poll for, which epoll_ctl refuses
// with EPERM: regular files, directories, /dev/null, /dev/zero and the files
// of /proc but the mount tables (systemd watches mountinfo) and /proc/sys.
// Those of /sys and cgroups have poll in Linux (kernfs), as /proc/sys.
func noPoll(f *File) bool {
	ops := f.Ops
	if d, ok := ops.(devFile); ok {
		ops = d.FileOps
	}
	switch ops.(type) {
	case *regFile, *dirFile, *fuseFile, *fuseDir, devNull, *devNull, devZero, *devZero, devFull, *devFull:
		return true
	case *genFile:
		if !strings.HasPrefix(f.Path, "/proc/") || strings.HasPrefix(f.Path, "/proc/sys/") {
			return false
		}
		switch f.Path[strings.LastIndexByte(f.Path, '/')+1:] {
		case "mounts", "mountinfo", "mountstats":
			return false
		}
		return true
	}
	return false
}

func (e *epollFile) Readiness(mask uint32) uint32 {
	if len(e.collect(1, false)) > 0 {
		return POLLIN & mask
	}
	return 0
}

func (e *epollFile) Release() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for f, m := range e.items {
		for _, it := range m {
			it.remove()
		}
		f.removeWatcher(e)
	}
	e.items = nil
}

// forget drops a file whose last reference is gone.
func (e *epollFile) forget(f *File) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, it := range e.items[f] {
		it.remove()
	}
	delete(e.items, f)
}

// collect returns up to max ready events. To consume them, it takes the
// ready items in the order of their seq and sends those it reports to the
// end, as Linux rotates its ready list.
func (e *epollFile) collect(max int, consume bool) []epollEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	type ready struct {
		it  *epollItem
		rev uint32
	}
	var rs []ready
scan:
	for f, m := range e.items {
		for _, it := range m {
			if it.disabled {
				continue
			}
			rev := f.Ops.Readiness(it.events|EPOLLERR|EPOLLHUP) & (it.events | EPOLLERR | EPOLLHUP)
			if rev == 0 {
				it.lastRev = 0
				continue
			}
			if it.events&EPOLLET != 0 && rev == it.lastRev && !it.edgePending() {
				continue
			}
			rs = append(rs, ready{it, rev})
			if !consume && len(rs) >= max {
				break scan
			}
		}
	}
	if len(rs) > max {
		slices.SortFunc(rs, func(a, b ready) int { return cmp.Compare(a.it.seq, b.it.seq) })
		rs = rs[:max]
	}
	out := make([]epollEvent, 0, len(rs))
	for _, r := range rs {
		out = append(out, epollEvent{r.rev, r.it.data})
		if consume {
			e.seq++
			r.it.seq = e.seq
			r.it.lastRev = r.rev
			r.it.clearEdge()
			if r.it.events&EPOLLONESHOT != 0 {
				r.it.disabled = true
			}
		}
	}
	return out
}

// Edge-triggered emulation: a queue notification on the file re-arms the edge.
func (it *epollItem) edgePending() bool {
	select {
	case <-it.ch:
		select {
		case it.ch <- struct{}{}:
		default:
		}
		return true
	default:
		return false
	}
}

func (it *epollItem) clearEdge() {
	select {
	case <-it.ch:
	default:
	}
}

type epollEvent struct {
	events uint32
	data   uint64
}

func (t *Thread) sysEpollCreate(flags int) uint64 {
	if flags&^O_CLOEXEC != 0 {
		return errno(EINVAL)
	}
	e := &epollFile{items: map[*File]map[int]*epollItem{}, kick: make(chan struct{}, 1)}
	f := NewFile(e, nil, O_RDWR, "anon_inode:[eventpoll]")
	return t.newFD(f, flags&O_CLOEXEC != 0)
}

func (t *Thread) sysEpollCtl(epfd, op, fd int, evAddr uint64) uint64 {
	ef, err := t.getFile(epfd)
	if err != nil {
		return errno(err)
	}
	defer ef.DecRef()
	e, ok := ef.Ops.(*epollFile)
	if !ok {
		return errno(EINVAL)
	}
	e.self = ef
	f, err := t.getIOFile(fd) // O_PATH: EBADF
	if err != nil {
		return errno(err)
	}
	// Dropped after e.mu is released: the last reference calls e.forget.
	defer f.DecRef()
	if f == ef {
		return errno(EINVAL)
	}
	if noPoll(f) {
		return errno(EPERM)
	}
	if c, ok := f.Ops.(*epollFile); ok && op == EPOLL_CTL_ADD {
		// A loop of instances is ELOOP; a chain longer than Linux allows,
		// EINVAL.
		var loop bool
		down := epollDepthDown(c, e, 1, &loop)
		if loop {
			return errno(ELOOP)
		}
		if epollDepthUp(e, 1)+down > epollMaxNests+1 {
			return errno(EINVAL)
		}
	}
	var events uint32
	var data uint64
	if op != EPOLL_CTL_DEL {
		var b [epollEventSize]byte
		if err := t.P.MM.CopyIn(evAddr, b[:]); err != nil {
			return errno(EFAULT)
		}
		events = binary.LittleEndian.Uint32(b[0:])
		data = binary.LittleEndian.Uint64(b[epollDataOff:])
	}
	if op != EPOLL_CTL_DEL && events&EPOLLEXCLUSIVE != 0 {
		// As Linux: only with EPOLL_CTL_ADD, not on an epoll instance, and
		// with no flags but these.
		const allowed = EPOLLIN | EPOLLOUT | EPOLLERR | EPOLLHUP | EPOLLWAKEUP | EPOLLET | EPOLLEXCLUSIVE | 0x40 | 0x100 // RDNORM, WRNORM
		if _, ok := f.Ops.(*epollFile); ok || op == EPOLL_CTL_MOD || events&^allowed != 0 {
			return errno(EINVAL)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.items[f]
	it := m[fd]
	switch op {
	case EPOLL_CTL_ADD:
		if it != nil {
			return errno(EEXIST)
		}
		if m == nil {
			m = map[int]*epollItem{}
			e.items[f] = m
			f.addWatcher(e)
		}
		it = &epollItem{f: f, fd: fd, events: events, data: data,
			ch: make(chan struct{}, 1), done: make(chan struct{})}
		m[fd] = it
		e.watch(it)
		e.q.Notify()
	case EPOLL_CTL_MOD:
		if it == nil {
			return errno(ENOENT)
		}
		if it.events&EPOLLEXCLUSIVE != 0 {
			return errno(EINVAL)
		}
		it.events, it.data, it.disabled, it.lastRev = events, data, false, 0
		if q := f.Ops.Queue(); q != nil {
			q.SubscribeMask(it.ch, it.mask())
			q.SubscribeMask(it.relay, it.mask())
		}
		e.q.Notify()
	case EPOLL_CTL_DEL:
		if it == nil {
			return errno(ENOENT)
		}
		delete(m, fd)
		it.remove()
		if len(m) == 0 {
			delete(e.items, f)
			f.removeWatcher(e)
		}
	default:
		return errno(EINVAL)
	}
	return 0
}

// watch starts delivering readiness changes of a new item.
func (e *epollFile) watch(it *epollItem) {
	q := it.f.Ops.Queue()
	if q == nil {
		return
	}
	// Forward per-item notifications to the epoll's own queue. The relay is
	// subscribed before epoll_ctl returns: a program that adds a socket and
	// waits at once (nginx after accept) would otherwise miss what arrives
	// before the goroutine runs, and sleep until epoll_wait polls again.
	relay := make(chan struct{}, 1)
	it.relay = relay
	if it.events&EPOLLEXCLUSIVE != 0 {
		// One wakeup for one of the instances that have it, through the
		// relay alone: forward sets the edge of the one woken.
		q.SubscribeExclusive(relay, it.mask(), e.waiting)
	} else {
		q.SubscribeMask(it.ch, it.mask())
		q.SubscribeMask(relay, it.mask())
	}
	go e.forward(it, q, relay, it.events&EPOLLEXCLUSIVE != 0)
}

// forward relays a watched file's readiness changes to the epoll queue.
// It exits once the item is removed.
//
// The edge (it.ch) is the file's to set, at the wakeup itself: set here as
// well, after epoll_wait may have taken it, it would be a second edge for
// one change (the read end of a pipe reported again after a read of part).
// Only an EPOLLEXCLUSIVE item, whose wakeup comes through the relay alone,
// gets it here.
func (e *epollFile) forward(it *epollItem, q *WaitQueue, relay chan struct{}, exclusive bool) {
	defer q.Unsubscribe(relay)
	for {
		select {
		case <-it.done:
			return
		case <-relay:
		}
		if exclusive {
			select {
			case it.ch <- struct{}{}:
			default:
			}
		}
		e.q.Notify()
	}
}

func (t *Thread) sysEpollWait(epfd int, evAddr uint64, maxev int, timeoutMs int, sigmask uint64, d time.Duration) uint64 {
	if maxev <= 0 || maxev > 1<<16 {
		return errno(EINVAL)
	}
	ef, err := t.getFile(epfd)
	if err != nil {
		return errno(err)
	}
	defer ef.DecRef()
	e, ok := ef.Ops.(*epollFile)
	if !ok {
		return errno(EINVAL)
	}
	if err := t.withSigmask(sigmask); err != nil {
		return errno(err)
	}
	defer t.restoreSavedMask()
	timeout := d
	if d == -2 {
		timeout = -1
		if timeoutMs >= 0 {
			timeout = time.Duration(timeoutMs) * time.Millisecond
		}
	}
	var evs []epollEvent
	check := func() bool {
		evs = e.collect(maxev, true)
		return len(evs) > 0
	}
	e.waiters.Add(1)
	defer e.waiters.Add(-1)
	ch := make(chan struct{}, 1)
	e.q.Subscribe(ch)
	defer e.q.Unsubscribe(ch)
	dl := deadlineFrom(timeout)
	for !check() {
		rem := dl.remaining()
		if rem == 0 {
			return 0
		}
		if rem < 0 || rem > pollBackstop {
			rem = pollBackstop
		}
		if err := t.Block(ch, rem); err == EINTR {
			if check() { // as ep_poll: events before the signal
				break
			}
			return errno(EINTR)
		}
	}
	b := make([]byte, epollEventSize*len(evs))
	for i, ev := range evs {
		binary.LittleEndian.PutUint32(b[epollEventSize*i:], ev.events)
		binary.LittleEndian.PutUint64(b[epollEventSize*i+epollDataOff:], ev.data)
	}
	if err := t.P.MM.CopyOut(evAddr, b); err != nil {
		return errno(EFAULT)
	}
	return uint64(len(evs))
}

// ---- eventfd ----

type eventFD struct {
	fileBase
	mu        sync.Mutex
	count     uint64
	semaphore bool
	q         WaitQueue
}

func (e *eventFD) Queue() *WaitQueue { return &e.q }

func (e *eventFD) Readiness(mask uint32) uint32 {
	e.mu.Lock()
	defer e.mu.Unlock()
	var r uint32
	if e.count > 0 {
		r |= POLLIN
	}
	if e.count < ^uint64(0)-1 {
		r |= POLLOUT
	}
	if e.count == ^uint64(0) {
		// Overflowed by signal: Linux reports POLLERR, whatever was asked.
		r |= POLLERR
	}
	return r & (mask | POLLERR)
}

// signal adds n from the kernel side (AIO), which cannot wait: as in Linux, the
// count stops at UINT64_MAX, which write cannot reach and poll reports as
// POLLERR.
func (e *eventFD) signal(n uint64) {
	e.mu.Lock()
	if ^uint64(0)-e.count < n {
		n = ^uint64(0) - e.count
	}
	e.count += n
	e.mu.Unlock()
	e.q.Notify()
}

func (e *eventFD) Read(t *Thread, f *File, p []byte) (int, error) {
	if len(p) < 8 {
		return 0, EINVAL
	}
	var ch chan struct{} // subscribed before the first wait
	defer func() {
		if ch != nil {
			e.q.Unsubscribe(ch)
		}
	}()
	for {
		e.mu.Lock()
		if e.count > 0 {
			v := e.count
			if e.semaphore {
				v = 1
			}
			e.count -= v
			e.mu.Unlock()
			binary.LittleEndian.PutUint64(p, v)
			e.q.Notify()
			return 8, nil
		}
		e.mu.Unlock()
		if f.NonBlock() {
			return 0, EAGAIN
		}
		if ch == nil {
			ch = make(chan struct{}, 1)
			e.q.Subscribe(ch)
			continue
		}
		if err := t.Block(ch, -1); err == EINTR {
			return 0, ERESTARTSYS
		}
	}
}

func (e *eventFD) Write(t *Thread, f *File, p []byte) (int, error) {
	if len(p) < 8 {
		return 0, EINVAL
	}
	v := binary.LittleEndian.Uint64(p)
	if v == ^uint64(0) {
		return 0, EINVAL
	}
	var ch chan struct{} // subscribed before the first wait
	defer func() {
		if ch != nil {
			e.q.Unsubscribe(ch)
		}
	}()
	for {
		// The count stays below UINT64_MAX: a write that would reach it waits
		// for a read, as in Linux.
		e.mu.Lock()
		if ^uint64(0)-e.count > v {
			e.count += v
			e.mu.Unlock()
			e.q.Notify()
			return 8, nil
		}
		e.mu.Unlock()
		if f.NonBlock() {
			return 0, EAGAIN
		}
		if ch == nil {
			ch = make(chan struct{}, 1)
			e.q.Subscribe(ch)
			continue
		}
		if err := t.Block(ch, -1); err == EINTR {
			return 0, ERESTARTSYS
		}
	}
}

func (t *Thread) sysEventfd(initval uint32, flags int) uint64 {
	const EFD_SEMAPHORE = 1
	// Other flags are EINVAL, as programs find out: Chrome's mojo checks
	// for eventfd2 with flags of ~0, and stops if it gets a descriptor.
	if flags&^(EFD_SEMAPHORE|O_NONBLOCK|O_CLOEXEC) != 0 {
		return errno(EINVAL)
	}
	e := &eventFD{count: uint64(initval), semaphore: flags&1 != 0}
	f := NewFile(e, nil, O_RDWR|flags&O_NONBLOCK, "anon_inode:[eventfd]")
	return t.newFD(f, flags&O_CLOEXEC != 0)
}

// ---- timerfd ----

type timerFD struct {
	fileBase
	mu       sync.Mutex
	clock    int
	timer    *time.Timer
	interval time.Duration
	next     time.Duration // monotonicNow
	expired  uint64
	q        WaitQueue
}

func (tf *timerFD) Queue() *WaitQueue { return &tf.q }

func (tf *timerFD) Readiness(mask uint32) uint32 {
	tf.mu.Lock()
	defer tf.mu.Unlock()
	if tf.expired > 0 {
		return POLLIN & mask
	}
	return 0
}

func (tf *timerFD) Read(t *Thread, f *File, p []byte) (int, error) {
	if len(p) < 8 {
		return 0, EINVAL
	}
	ch := make(chan struct{}, 1)
	tf.q.Subscribe(ch)
	defer tf.q.Unsubscribe(ch)
	for {
		tf.mu.Lock()
		if tf.expired > 0 {
			binary.LittleEndian.PutUint64(p, tf.expired)
			tf.expired = 0
			tf.mu.Unlock()
			return 8, nil
		}
		tf.mu.Unlock()
		if f.NonBlock() {
			return 0, EAGAIN
		}
		if err := t.Block(ch, -1); err == EINTR {
			return 0, ERESTARTSYS
		}
	}
}

func (tf *timerFD) fire() {
	tf.mu.Lock()
	if left := tf.next - monotonicNow(); left > 0 && tf.timer != nil { // see Thread.Block
		tf.timer.Reset(left)
		tf.mu.Unlock()
		return
	}
	tf.expired++
	if tf.interval > 0 {
		tf.next += tf.interval
		d := tf.next - monotonicNow()
		if d < 0 {
			// Catch up on missed intervals.
			missed := uint64(-d/tf.interval) + 1
			tf.expired += missed - 1
			tf.next += time.Duration(missed-1) * tf.interval
			d = tf.next - monotonicNow()
			if d < 0 {
				d = 0
			}
		}
		tf.timer = time.AfterFunc(d, tf.fire)
	} else {
		tf.timer = nil
	}
	tf.mu.Unlock()
	tf.q.Notify()
}

func (tf *timerFD) Release() {
	tf.mu.Lock()
	if tf.timer != nil {
		tf.timer.Stop()
	}
	tf.mu.Unlock()
}

func (t *Thread) sysTimerfdCreate(clock, flags int) uint64 {
	switch clock {
	case 0, 1, 7, 8, 9: // REALTIME, MONOTONIC, BOOTTIME and the alarms
	default:
		return errno(EINVAL)
	}
	if flags&^(O_CLOEXEC|O_NONBLOCK) != 0 {
		return errno(EINVAL)
	}
	tf := &timerFD{clock: clock}
	f := NewFile(tf, nil, O_RDWR|flags&O_NONBLOCK, "anon_inode:[timerfd]")
	return t.newFD(f, flags&O_CLOEXEC != 0)
}

// validItimerspec reports whether both timespecs of struct itimerspec are
// valid (timespec64_valid): seconds not negative, nanoseconds below one second.
func validItimerspec(b []byte) bool {
	le := binary.LittleEndian
	for _, o := range []int{0, 16} {
		if int64(le.Uint64(b[o:])) < 0 || le.Uint64(b[o+8:]) >= 1e9 {
			return false
		}
	}
	return true
}

func readItimerspec(b []byte) (interval, value time.Duration) {
	le := binary.LittleEndian
	interval = time.Duration(le.Uint64(b[0:]))*time.Second + time.Duration(le.Uint64(b[8:]))
	value = time.Duration(le.Uint64(b[16:]))*time.Second + time.Duration(le.Uint64(b[24:]))
	return
}

func (tf *timerFD) current() []byte {
	b := make([]byte, 32)
	le := binary.LittleEndian
	le.PutUint64(b[0:], uint64(tf.interval/time.Second))
	le.PutUint64(b[8:], uint64(tf.interval%time.Second))
	if tf.timer != nil {
		rem := tf.next - monotonicNow()
		if rem < 0 {
			rem = 1
		}
		le.PutUint64(b[16:], uint64(rem/time.Second))
		le.PutUint64(b[24:], uint64(rem%time.Second))
	}
	return b
}

func (t *Thread) sysTimerfdSettime(fd, flags int, newv, oldv uint64) uint64 {
	f, err := t.getFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	tf, ok := f.Ops.(*timerFD)
	if !ok {
		return errno(EINVAL)
	}
	if flags&^3 != 0 { // TFD_TIMER_ABSTIME, TFD_TIMER_CANCEL_ON_SET
		return errno(EINVAL)
	}
	var b [32]byte
	if err := t.P.MM.CopyIn(newv, b[:]); err != nil {
		return errno(EFAULT)
	}
	if !validItimerspec(b[:]) {
		return errno(EINVAL)
	}
	interval, value := readItimerspec(b[:])
	tf.mu.Lock()
	if oldv != 0 {
		if err := t.P.MM.CopyOut(oldv, tf.current()); err != nil {
			tf.mu.Unlock()
			return errno(EFAULT)
		}
	}
	if tf.timer != nil {
		tf.timer.Stop()
		tf.timer = nil
	}
	tf.expired = 0
	tf.interval = interval
	if value > 0 {
		if flags&1 != 0 { // TFD_TIMER_ABSTIME
			now := t.P.k.clockNow(tf.clock)
			value -= now
			if value < 0 {
				value = 0
			}
		}
		tf.next = monotonicAfter(value)
		tf.timer = time.AfterFunc(value, tf.fire)
	}
	tf.mu.Unlock()
	return 0
}

func (t *Thread) sysTimerfdGettime(fd int, cur uint64) uint64 {
	f, err := t.getFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	tf, ok := f.Ops.(*timerFD)
	if !ok {
		return errno(EINVAL)
	}
	tf.mu.Lock()
	b := tf.current()
	tf.mu.Unlock()
	return errno(t.P.MM.CopyOut(cur, b))
}

// ---- signalfd ----

type signalFD struct {
	fileBase
	mu   sync.Mutex
	mask uint64
	p    *Process
}

// Queue is the process's: it is notified when a signal is queued for it
// (Process.sigQ), which is when the signalfd may become readable.
func (s *signalFD) Queue() *WaitQueue { return &s.p.sigQ }

func (s *signalFD) pendingFor(t *Thread) uint64 {
	pend := s.p.sharedPending.pending()
	if t != nil {
		pend |= t.pending.pending()
	}
	return pend & s.mask
}

func (s *signalFD) Readiness(mask uint32) uint32 {
	s.mu.Lock()
	m := s.mask
	s.mu.Unlock()
	pend := s.p.sharedPending.pending()
	s.p.mu.Lock()
	for _, t := range s.p.threads {
		pend |= t.pending.pending()
	}
	s.p.mu.Unlock()
	if pend&m != 0 {
		return POLLIN & mask
	}
	return 0
}

func (s *signalFD) Read(t *Thread, f *File, p []byte) (int, error) {
	if len(p) < 128 {
		return 0, EINVAL
	}
	n := 0
	var ch chan struct{}
	for {
		for n+128 <= len(p) {
			s.mu.Lock()
			m := s.mask
			s.mu.Unlock()
			si, ok := t.pending.pop(^m)
			if !ok {
				si, ok = t.P.sharedPending.pop(^m)
			}
			if !ok {
				break
			}
			b := make([]byte, 128)
			le := binary.LittleEndian
			le.PutUint32(b[0:], uint32(si.Signo))
			le.PutUint32(b[4:], uint32(si.Errno))
			le.PutUint32(b[8:], uint32(si.Code))
			le.PutUint32(b[12:], uint32(si.PID))
			le.PutUint32(b[16:], si.UID)
			le.PutUint32(b[20:], uint32(si.FD))
			le.PutUint32(b[24:], uint32(si.TimerID))
			le.PutUint32(b[28:], uint32(si.Band))
			le.PutUint32(b[32:], uint32(si.Overrun))
			le.PutUint32(b[40:], uint32(si.Status)) // ssi_status
			le.PutUint32(b[44:], uint32(si.Value))  // ssi_int
			le.PutUint64(b[48:], si.Value)          // ssi_ptr
			le.PutUint64(b[72:], si.Addr)
			copy(p[n:], b)
			n += 128
		}
		if n > 0 {
			return n, nil
		}
		if f.NonBlock() {
			return 0, EAGAIN
		}
		if ch == nil {
			// A signal for another thread does not interrupt this one.
			ch = make(chan struct{}, 1)
			s.p.sigQ.Subscribe(ch)
			defer s.p.sigQ.Unsubscribe(ch)
			continue // one may have come meanwhile
		}
		if err := t.Block(ch, -1); err == EINTR {
			// Signals in our mask are blocked, so a wake means one arrived
			// that we may be able to read; only bail for others.
			if t.signalPending() {
				return 0, ERESTARTSYS
			}
		}
	}
}

func (t *Thread) sysSignalfd(fd int, maskAddr, size uint64, flags int) uint64 {
	var b [8]byte
	if err := t.P.MM.CopyIn(maskAddr, b[:]); err != nil {
		return errno(EFAULT)
	}
	mask := binary.LittleEndian.Uint64(b[:]) &^ unblockable
	if fd != -1 {
		f, err := t.getFile(fd)
		if err != nil {
			return errno(err)
		}
		defer f.DecRef()
		s, ok := f.Ops.(*signalFD)
		if !ok {
			return errno(EINVAL)
		}
		s.mu.Lock()
		s.mask = mask
		s.mu.Unlock()
		return uint64(fd)
	}
	s := &signalFD{mask: mask, p: t.P}
	f := NewFile(s, nil, O_RDONLY|flags&O_NONBLOCK, "anon_inode:[signalfd]")
	return t.newFD(f, flags&O_CLOEXEC != 0)
}
