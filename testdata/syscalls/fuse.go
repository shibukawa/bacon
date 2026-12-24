package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// A FUSE daemon of its own, on /dev/fuse with the raw protocol, and what the
// kernel makes of it: lookups, attributes, directories, reads and writes,
// files made, renamed and removed, the daemon's notifications, an
// interrupted request, the unmount, and a daemon that goes away.
func init() { checks["fuse"] = checkFuse }

// Opcodes and notifications of FUSE.
const (
	fLookup      = 1
	fForget      = 2
	fGetattr     = 3
	fSetattr     = 4
	fMknod       = 8
	fMkdir       = 9
	fUnlink      = 10
	fRmdir       = 11
	fRename      = 12
	fOpen        = 14
	fRead        = 15
	fWrite       = 16
	fStatfs      = 17
	fRelease     = 18
	fFlush       = 25
	fInit        = 26
	fOpendir     = 27
	fReaddir     = 28
	fReleasedir  = 29
	fCreate      = 35
	fInterrupt   = 36
	fInvalInode  = 2
	fInvalEntry  = 3
	fuseDevClone = 0x8004e500
)

type fnode struct {
	id       uint64
	mode     uint32
	data     []byte
	children map[string]uint64
}

type fuseSrv struct {
	mu    sync.Mutex
	nodes map[uint64]*fnode
	next  uint64
	ops   map[uint32]int
	// negative is a name that LOOKUP says is not there, for an hour.
	negative string
	// slow is a file whose READ is answered only when it is interrupted;
	// slowReq is the unique of that READ, and slowRead is told of it.
	slowReq  uint64
	slowRead chan struct{}
	intr     chan uint64
	// hang is a name whose LOOKUP makes the daemon close its device.
	hang  string
	hangs chan struct{}
	// spliced counts the requests read by splice.
	spliced int
}

func newFuseSrv() *fuseSrv {
	s := &fuseSrv{nodes: map[uint64]*fnode{}, next: 2, ops: map[uint32]int{},
		slowRead: make(chan struct{}, 1), intr: make(chan uint64, 1), hangs: make(chan struct{}, 1)}
	s.nodes[1] = &fnode{id: 1, mode: unix.S_IFDIR | 0o755, children: map[string]uint64{}}
	return s
}

func (s *fuseSrv) add(dir uint64, name string, mode uint32, data []byte) uint64 {
	n := &fnode{id: s.next, mode: mode, data: data}
	if mode&unix.S_IFMT == unix.S_IFDIR {
		n.children = map[string]uint64{}
	}
	s.next++
	s.nodes[n.id] = n
	s.nodes[dir].children[name] = n.id
	return n.id
}

func (s *fuseSrv) count(op uint32) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ops[op]
}

type fbuf []byte

func (b fbuf) u32(v uint32) fbuf { return binary.LittleEndian.AppendUint32(b, v) }
func (b fbuf) u64(v uint64) fbuf { return binary.LittleEndian.AppendUint64(b, v) }

func (s *fuseSrv) attr(b fbuf, n *fnode) fbuf {
	nlink := uint32(1)
	if n.children != nil {
		nlink = 2
	}
	b = b.u64(n.id + 1000).u64(uint64(len(n.data))).u64(uint64(len(n.data)+511) / 512)
	b = b.u64(1700000000).u64(1700000000).u64(1700000000).u32(0).u32(0).u32(0)
	return b.u32(n.mode).u32(nlink).u32(0).u32(0).u32(0).u32(4096).u32(0)
}

// entry is a struct fuse_entry_out, valid for an hour.
func (s *fuseSrv) entry(n *fnode) fbuf {
	return s.attr(fbuf(nil).u64(n.id).u64(0).u64(3600).u64(3600).u32(0).u32(0), n)
}

func cstr(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		return string(b[:i])
	}
	return string(b)
}

func reply(fd int, unique uint64, errno syscall.Errno, body []byte) {
	b := fbuf(nil).u32(uint32(16 + len(body))).u32(uint32(-int32(errno))).u64(unique)
	unix.Write(fd, append(b, body...))
}

// serve answers the requests read from fd until it fails: ENODEV when it
// is unmounted. With splice it reads them as libfuse does when it can:
// spliced into a pipe, and read from there.
func (s *fuseSrv) serve(fd int, done chan<- error, splice bool) {
	buf := make([]byte, 1<<20+4096)
	le := binary.LittleEndian
	var p [2]int
	if splice {
		must(unix.Pipe2(p[:], unix.O_CLOEXEC))
		_, err := unix.FcntlInt(uintptr(p[1]), unix.F_SETPIPE_SZ, 1<<20)
		must(err)
	}
	for {
		n, err := 0, error(nil)
		if splice {
			var k int64
			// libfuse asks for its buffer (max_write and a page), more than
			// the pipe holds: what the kernel checks is what is asked.
			if k, err = unix.Splice(fd, nil, p[1], nil, len(buf), 0); err == nil {
				n, err = unix.Read(p[0], buf[:k])
				if err == nil && int64(n) != k {
					err = unix.EIO
				}
			}
		} else {
			n, err = unix.Read(fd, buf)
		}
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			done <- err
			return
		}
		m := buf[:n]
		op, unique, id := le.Uint32(m[4:]), le.Uint64(m[8:]), le.Uint64(m[16:])
		in := m[40:]
		s.mu.Lock()
		s.ops[op]++
		if splice {
			s.spliced++
		}
		node := s.nodes[id]
		var out []byte
		var e syscall.Errno
		switch {
		case op == fInit:
			out = fbuf(nil).u32(7).u32(31).u32(le.Uint32(in[8:])).u32(le.Uint32(in[12:]) & (1<<3 | 1<<5 | 1<<22)).
				u32(16).u32(1 << 20).u32(1).u32(256).u32(0) // max_write and max_pages as libfuse's: 1 MiB
			out = append(out, make([]byte, 64-len(out))...)
		case op == fForget:
			s.mu.Unlock()
			continue
		case op == fInterrupt:
			old := le.Uint64(in)
			if old == s.slowReq {
				s.slowReq = 0
				s.mu.Unlock()
				reply(fd, old, unix.EINTR, nil)
				s.intr <- old
				continue
			}
			s.mu.Unlock()
			continue
		case node == nil:
			e = unix.ENOENT
		case op == fLookup:
			name := cstr(in)
			if name == s.hang {
				s.mu.Unlock()
				unix.Close(fd)
				s.hangs <- struct{}{}
				done <- nil
				return
			}
			if c, ok := node.children[name]; ok {
				out = s.entry(s.nodes[c])
			} else if name == s.negative {
				out = s.attr(fbuf(nil).u64(0).u64(0).u64(3600).u64(0).u32(0).u32(0), node)
			} else {
				e = unix.ENOENT
			}
		case op == fGetattr:
			out = s.attr(fbuf(nil).u64(3600).u32(0).u32(0), node)
		case op == fSetattr:
			valid := le.Uint32(in)
			if valid&(1<<3) != 0 { // size
				size := le.Uint64(in[16:])
				node.data = append(node.data, make([]byte, max(0, int(size)-len(node.data)))...)[:size]
			}
			if valid&1 != 0 {
				node.mode = node.mode&unix.S_IFMT | le.Uint32(in[68:])&0o7777
			}
			out = s.attr(fbuf(nil).u64(3600).u32(0).u32(0), node)
		case op == fOpen, op == fOpendir:
			if op == fOpen && le.Uint32(in)&unix.O_TRUNC != 0 {
				node.data = nil
			}
			out = fbuf(nil).u64(id * 10).u32(0).u32(0)
		case op == fRead:
			off, size := le.Uint64(in[8:]), le.Uint32(in[16:])
			if strings.HasPrefix(string(node.data), "slow") {
				s.slowReq = unique
				s.mu.Unlock()
				s.slowRead <- struct{}{}
				continue
			}
			if off < uint64(len(node.data)) {
				out = node.data[off:min(uint64(len(node.data)), off+uint64(size))]
			}
		case op == fWrite:
			off, size := le.Uint64(in[8:]), le.Uint32(in[16:])
			data := in[40 : 40+size]
			if end := int(off) + len(data); end > len(node.data) {
				node.data = append(node.data, make([]byte, end-len(node.data))...)
			}
			copy(node.data[off:], data)
			out = fbuf(nil).u32(size).u32(0)
		case op == fReaddir:
			off, size := le.Uint64(in[8:]), le.Uint32(in[16:])
			names := []string{".", ".."}
			var ids []uint64
			for k := range node.children {
				names = append(names, k)
			}
			sort.Strings(names[2:])
			for _, k := range names {
				ids = append(ids, node.children[k])
			}
			for i := int(off); i < len(names); i++ {
				nl := len(names[i])
				rec := (24 + nl + 7) &^ 7
				if len(out)+rec > int(size) {
					break
				}
				typ := uint32(4)
				if c := s.nodes[ids[i]]; c != nil && c.children == nil {
					typ = 8
				}
				d := fbuf(nil).u64(ids[i] + 1000).u64(uint64(i + 1)).u32(uint32(nl)).u32(typ)
				d = append(d, names[i]...)
				out = append(out, append(d, make([]byte, rec-len(d))...)...)
			}
			if out == nil {
				out = []byte{}
			}
		case op == fCreate, op == fMkdir:
			mode, name := unix.S_IFDIR|le.Uint32(in), cstr(in[8:])
			if op == fCreate {
				mode, name = le.Uint32(in[4:]), cstr(in[16:])
			}
			if _, ok := node.children[name]; ok {
				e = unix.EEXIST
				break
			}
			c := s.nodes[s.add(id, name, mode, nil)]
			out = s.entry(c)
			if op == fCreate {
				out = fbuf(out).u64(c.id * 10).u32(0).u32(0)
			}
		case op == fUnlink, op == fRmdir:
			name := cstr(in)
			c, ok := node.children[name]
			switch {
			case !ok:
				e = unix.ENOENT
			case op == fRmdir && len(s.nodes[c].children) > 0:
				e = unix.ENOTEMPTY
			default:
				delete(node.children, name)
			}
		case op == fRename:
			to := s.nodes[le.Uint64(in)]
			names := bytes.SplitN(in[8:], []byte{0}, 3)
			c, ok := node.children[string(names[0])]
			if !ok || to == nil {
				e = unix.ENOENT
				break
			}
			delete(node.children, string(names[0]))
			to.children[string(names[1])] = c
		case op == fStatfs:
			out = fbuf(nil).u64(1000).u64(600).u64(500).u64(100).u64(50).u32(4096).u32(255).u32(4096).u32(0)
			out = append(out, make([]byte, 24)...)
		case op == fRelease, op == fReleasedir, op == fFlush:
		default:
			e = unix.ENOSYS
		}
		s.mu.Unlock()
		reply(fd, unique, e, out)
	}
}

// notify writes a notification.
func notify(fd int, code uint32, body []byte) error {
	b := fbuf(nil).u32(uint32(16 + len(body))).u32(code).u64(0)
	_, err := unix.Write(fd, append(b, body...))
	return err
}

func fuseMount(dir string, fd int) error {
	must(os.MkdirAll(dir, 0o755))
	opts := "fd=" + strconv.Itoa(fd) + ",rootmode=40000,user_id=0,group_id=0,allow_other"
	return unix.Mount("fuse", dir, "fuse", unix.MS_NOSUID|unix.MS_NODEV, opts)
}

func checkFuse() {
	fd, err := unix.Open("/dev/fuse", unix.O_RDWR|unix.O_CLOEXEC, 0)
	must(err)
	var st unix.Stat_t
	must(unix.Fstat(fd, &st))
	check(st.Mode&unix.S_IFMT == unix.S_IFCHR && unix.Major(st.Rdev) == 10 && unix.Minor(st.Rdev) == 229, "/dev/fuse: %o %x", st.Mode, st.Rdev)
	_, err = unix.Read(fd, make([]byte, 8192))
	check(err == unix.EPERM, "read of /dev/fuse before a mount: %v", err)

	s := newFuseSrv()
	s.add(1, "hello", unix.S_IFREG|0o644, []byte("hello, fuse\n"))
	sub := s.add(1, "sub", unix.S_IFDIR|0o755, nil)
	big := make([]byte, 300<<10)
	for i := range big {
		big[i] = byte(i * 7)
	}
	s.add(sub, "big", unix.S_IFREG|0o644, big)
	s.add(1, "slow", unix.S_IFREG|0o644, []byte("slow"))
	many := s.add(1, "many", unix.S_IFDIR|0o755, nil)
	for i := range 300 {
		s.add(many, fmt.Sprintf("entry-with-a-long-name-%03d", i), unix.S_IFREG|0o644, nil)
	}
	s.negative = "late"

	const mnt = "/mnt-fuse"
	must(fuseMount(mnt, fd))
	// A second device file on the connection, for a thread of its own.
	fd2, err := unix.Open("/dev/fuse", unix.O_RDWR|unix.O_CLOEXEC, 0)
	must(err)
	_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd2), fuseDevClone, uintptr(unsafe.Pointer(&fd)))
	check(e == 0, "FUSE_DEV_IOC_CLONE: %v", e)
	_, _, e = unix.Syscall(unix.SYS_IOCTL, uintptr(fd2), 0x4004e57e, 0) // PASSTHROUGH_OPEN_V2
	check(e == unix.ENOTTY, "FUSE_DEV_IOC_PASSTHROUGH_OPEN: %v", e)
	done := make(chan error, 2)
	go s.serve(fd, done, false)
	go s.serve(fd2, done, true)

	must(unix.Stat(mnt, &st))
	check(st.Mode == unix.S_IFDIR|0o755 && st.Ino == 1001 && st.Nlink == 2, "stat of the root: %o ino %d nlink %d", st.Mode, st.Ino, st.Nlink)
	b, err := os.ReadFile(mnt + "/hello")
	check(err == nil && string(b) == "hello, fuse\n", "read: %q %v", b, err)
	must(unix.Stat(mnt+"/hello", &st))
	check(st.Size == 12 && st.Mode == unix.S_IFREG|0o644 && st.Ino == s.nodes[2].id+1000, "stat: %+v", st)
	lookups := s.count(fLookup)
	unix.Stat(mnt+"/hello", &st)
	check(s.count(fLookup) == lookups, "a valid entry was looked up again")
	b, err = os.ReadFile(mnt + "/sub/big")
	check(err == nil && bytes.Equal(b, big), "read of 300 KiB: %d bytes %v", len(b), err)
	_, err = os.Stat(mnt + "/nothing")
	check(errors.Is(err, os.ErrNotExist), "stat of nothing: %v", err)

	ents, err := os.ReadDir(mnt)
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	check(err == nil && strings.Join(names, " ") == "hello many slow sub", "readdir: %v %v", names, err)
	check(len(ents) == 4 && ents[3].IsDir() && !ents[0].IsDir(), "readdir types")
	ents, err = os.ReadDir(mnt + "/many")
	check(err == nil && len(ents) == 300, "readdir of 300 entries: %d %v", len(ents), err)

	// Made, written, renamed and removed.
	must(os.WriteFile(mnt+"/new", []byte("written"), 0o600))
	b, err = os.ReadFile(mnt + "/new")
	check(err == nil && string(b) == "written", "read of a file written: %q %v", b, err)
	f, err := os.OpenFile(mnt+"/new", os.O_WRONLY|os.O_APPEND, 0)
	must(err)
	f.WriteString(" more")
	f.Close()
	b, _ = os.ReadFile(mnt + "/new")
	check(string(b) == "written more", "O_APPEND: %q", b)
	must(os.Truncate(mnt+"/new", 4))
	b, _ = os.ReadFile(mnt + "/new")
	check(string(b) == "writ", "truncate: %q", b)
	must(os.Mkdir(mnt+"/d", 0o755))
	must(os.Rename(mnt+"/new", mnt+"/d/moved"))
	_, err = os.Stat(mnt + "/new")
	check(errors.Is(err, os.ErrNotExist), "the old name after rename: %v", err)
	b, err = os.ReadFile(mnt + "/d/moved")
	check(err == nil && string(b) == "writ", "read after rename: %q %v", b, err)
	check(errors.Is(os.Remove(mnt+"/d"), unix.ENOTEMPTY), "rmdir of a full directory")
	must(os.Remove(mnt + "/d/moved"))
	must(os.Remove(mnt + "/d"))
	_, err = os.Stat(mnt + "/d")
	check(errors.Is(err, os.ErrNotExist), "a removed directory: %v", err)
	check(s.count(fFlush) > 0 && s.count(fCreate) == 1 && s.count(fMkdir) == 1, "FLUSH, CREATE and MKDIR: %v", s.ops)

	// A mapping reads through the daemon too.
	mfd, err := unix.Open(mnt+"/hello", unix.O_RDONLY, 0)
	must(err)
	mem, err := unix.Mmap(mfd, 0, 12, unix.PROT_READ, unix.MAP_PRIVATE)
	check(err == nil && string(mem) == "hello, fuse\n", "mmap: %q %v", mem, err)
	if err == nil {
		unix.Munmap(mem)
	}
	unix.Close(mfd)

	var fs unix.Statfs_t
	must(unix.Statfs(mnt, &fs))
	check(fs.Type == 0x65735546 && fs.Blocks == 1000 && fs.Bfree == 600 && fs.Bsize == 4096, "statfs: %+v", fs)
	_, err = unix.Getxattr(mnt+"/hello", "user.x", make([]byte, 16))
	check(err == unix.EOPNOTSUPP, "getxattr of a daemon without xattrs: %v", err)
	m, _ := os.ReadFile("/proc/self/mounts")
	check(strings.Contains(string(m), " /mnt-fuse fuse rw,nosuid,nodev,relatime,user_id=0,group_id=0,allow_other"), "/proc/self/mounts: %s", m)

	// The daemon's notifications: a negative entry valid for an hour is
	// gone when it says so, and stale attributes are asked for again.
	_, err = os.Stat(mnt + "/late")
	check(errors.Is(err, os.ErrNotExist), "late before: %v", err)
	s.mu.Lock()
	s.add(1, "late", unix.S_IFREG|0o644, []byte("late"))
	s.nodes[2].data = []byte("hello again, fuse\n")
	s.mu.Unlock()
	_, err = os.Stat(mnt + "/late")
	check(errors.Is(err, os.ErrNotExist), "a negative entry was not cached: %v", err)
	must(unix.Stat(mnt+"/hello", &st))
	check(st.Size == 12, "attributes valid for an hour were asked again: %d", st.Size)
	must(notify(fd, fInvalEntry, append(fbuf(nil).u64(1).u32(4).u32(0), "late\x00"...)))
	must(notify(fd, fInvalInode, fbuf(nil).u64(2).u64(0).u64(0)))
	_, err = os.Stat(mnt + "/late")
	check(err == nil, "late after FUSE_NOTIFY_INVAL_ENTRY: %v", err)
	must(unix.Stat(mnt+"/hello", &st))
	check(st.Size == 18, "size after FUSE_NOTIFY_INVAL_INODE: %d", st.Size)
	check(notify(fd, fInvalEntry, append(fbuf(nil).u64(999).u32(1).u32(0), "x\x00"...)) == unix.ENOENT, "notify of an unknown node")

	// A signal interrupts a request: INTERRUPT, and the daemon's EINTR.
	signal.Notify(make(chan os.Signal, 1), unix.SIGUSR1)
	res := make(chan error, 1)
	tid := make(chan int, 1)
	go func() {
		runtime.LockOSThread()
		tid <- unix.Gettid()
		rfd, err := unix.Open(mnt+"/slow", unix.O_RDONLY, 0)
		if err != nil {
			res <- err
			return
		}
		_, err = unix.Read(rfd, make([]byte, 16))
		unix.Close(rfd)
		res <- err
	}()
	t := <-tid
	select {
	case <-s.slowRead:
		time.Sleep(20 * time.Millisecond)
		unix.Tgkill(os.Getpid(), t, unix.SIGUSR1)
		select {
		case err := <-res:
			check(err == unix.EINTR, "interrupted read: %v", err)
			check(len(s.intr) == 1, "no INTERRUPT")
		case <-time.After(5 * time.Second):
			check(false, "an interrupted read did not end")
		}
	case err := <-res:
		check(false, "the slow read: %v", err)
	case <-time.After(5 * time.Second):
		check(false, "no READ of the slow file")
	}

	s.mu.Lock()
	check(s.spliced > 0, "no request was read by splice")
	s.mu.Unlock()

	// The unmount ends the daemon's reads with ENODEV.
	must(unix.Unmount(mnt, 0))
	for range 2 {
		select {
		case err := <-done:
			check(err == unix.ENODEV, "the daemon's read after the unmount: %v", err)
		case <-time.After(5 * time.Second):
			check(false, "the daemon was not told of the unmount")
		}
	}
	unix.Close(fd)
	unix.Close(fd2)

	// A daemon that goes away: what waits for it, and what comes after,
	// gets ENOTCONN.
	fd, err = unix.Open("/dev/fuse", unix.O_RDWR|unix.O_CLOEXEC, 0)
	must(err)
	s = newFuseSrv()
	s.hang = "hang"
	const mnt2 = "/mnt-fuse2"
	must(fuseMount(mnt2, fd))
	go s.serve(fd, done, false)
	stat := make(chan error, 1)
	go func() { stat <- unix.Stat(mnt2+"/hang", &unix.Stat_t{}) }()
	<-s.hangs
	select {
	case err := <-stat:
		check(err == unix.ENOTCONN, "a request of a daemon that closed its device: %v", err)
	case <-time.After(5 * time.Second):
		check(false, "a request of a daemon that is gone did not end")
	}
	<-done
	err = unix.Stat(mnt2, &st)
	check(err == unix.ENOTCONN, "stat of a mount without its daemon: %v", err)
	must(unix.Unmount(mnt2, 0))
}
