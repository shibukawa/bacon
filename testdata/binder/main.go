// Command binder checks /dev/binder with raw ioctls, in three processes: a
// context manager that keeps one object by name, a server that registers
// its object there, and this one, the client, which looks it up and calls
// it. Objects, file descriptors, a call back into the client while it
// waits for its reply, one-way calls in order, the death of the server and
// a call to it after it are checked. It prints "ok" when all is well.
package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	binderWriteRead     = 0xc0306201
	binderSetContextMgr = 0x40046207
	binderVersion       = 0xc0046209

	bcTransaction    = 0x40406300
	bcReply          = 0x40406301
	bcFreeBuffer     = 0x40086303
	bcAcquire        = 0x40046305
	bcIncrefsDone    = 0x40106308
	bcAcquireDone    = 0x40106309
	bcEnterLooper    = 0x630c
	bcRequestDeath   = 0x400c630e
	bcDeadBinderDone = 0x40086310

	brTransaction         = 0x80407202
	brReply               = 0x80407203
	brDeadReply           = 0x7205
	brTransactionComplete = 0x7206
	brIncrefs             = 0x80107207
	brAcquire             = 0x80107208
	brRelease             = 0x80107209
	brDecrefs             = 0x8010720a
	brNoop                = 0x720c
	brDeadBinder          = 0x8008720f
	brFailedReply         = 0x7211

	typeBinder = 0x73622a85
	typeHandle = 0x73682a85
	typeFD     = 0x66642a85

	tfOneWay = 1

	serverPtr, serverCookie = 0x1111, 0x2222
	clientPtr, clientCookie = 0x3333, 0x4444
)

// Calls.
const (
	codeAdd      = iota + 1 // manager: keep the object
	codeGet                 // manager: give it
	codeEcho                // server: "echo:" + data, and the content of a file
	codeCallback            // server: call the object sent, then reply what it said
	codeOneway              // server: note the data
	codeOrder               // server: the notes so far
	codeIsMine              // server: whether the object sent is its own
	codePing                // server: a one-way call to the object sent, then reply
)

var le = binary.LittleEndian

// conn is an open of the device, used by one OS thread.
type conn struct {
	fd   int
	mem  []byte
	base uintptr
}

func open() *conn {
	runtime.LockOSThread()
	fd, err := unix.Open("/dev/binder", unix.O_RDWR|unix.O_CLOEXEC, 0)
	must(err)
	var v int32
	ioctl(fd, binderVersion, uintptr(unsafe.Pointer(&v)))
	if v != 8 {
		fail("protocol version %d", v)
	}
	mem, err := unix.Mmap(fd, 0, 1<<20-2*4096, unix.PROT_READ, unix.MAP_PRIVATE|unix.MAP_NORESERVE)
	must(err)
	return &conn{fd: fd, mem: mem, base: uintptr(unsafe.Pointer(&mem[0]))}
}

func ioctl(fd int, cmd, arg uintptr) {
	for {
		_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), cmd, arg)
		if e == unix.EINTR {
			continue
		}
		if e != 0 {
			fail("ioctl %#x: %v", cmd, e)
		}
		return
	}
}

// talk writes cmds and reads what comes back.
func (c *conn) talk(cmds []byte, read bool) []byte {
	in := make([]byte, 4096)
	var bwr [6]uint64
	if len(cmds) > 0 {
		bwr[0], bwr[2] = uint64(len(cmds)), uint64(uintptr(unsafe.Pointer(&cmds[0])))
	}
	if read {
		bwr[3], bwr[5] = uint64(len(in)), uint64(uintptr(unsafe.Pointer(&in[0])))
	}
	ioctl(c.fd, binderWriteRead, uintptr(unsafe.Pointer(&bwr)))
	runtime.KeepAlive(cmds)
	if bwr[1] != bwr[0] {
		fail("wrote %d of %d bytes of commands", bwr[1], bwr[0])
	}
	return in[:bwr[4]]
}

// txn is a transaction or a reply as it arrives.
type txn struct {
	ptr, cookie uint64
	code, flags uint32
	pid         int32
	data        []byte
	objs        []uint64 // offsets of the objects in data
	buf         uint64   // to free
}

// obj makes a flat object: a binder (ptr, cookie), a handle or an fd.
func obj(typ uint32, a, b uint64) []byte {
	o := make([]byte, 24)
	le.PutUint32(o, typ)
	le.PutUint64(o[8:], a)
	le.PutUint64(o[16:], b)
	return o
}

// payload is data with objects in it.
type payload struct {
	data []byte
	offs []uint64
}

func (p *payload) add(b []byte) *payload { p.data = append(p.data, b...); return p }
func (p *payload) obj(o []byte) *payload {
	p.offs = append(p.offs, uint64(len(p.data)))
	return p.add(o)
}

func txnCmd(cmd uint32, handle uint32, code, flags uint32, p *payload) []byte {
	if p == nil {
		p = &payload{}
	}
	td := make([]byte, 64)
	le.PutUint32(td[0:], handle)
	le.PutUint32(td[16:], code)
	le.PutUint32(td[20:], flags)
	le.PutUint64(td[32:], uint64(len(p.data)))
	le.PutUint64(td[40:], uint64(8*len(p.offs)))
	keep := append([]byte(nil), p.data...)
	offs := make([]byte, 8*len(p.offs)+8)
	for i, o := range p.offs {
		le.PutUint64(offs[8*i:], o)
	}
	if len(keep) > 0 {
		le.PutUint64(td[48:], uint64(uintptr(unsafe.Pointer(&keep[0]))))
	}
	le.PutUint64(td[56:], uint64(uintptr(unsafe.Pointer(&offs[0]))))
	pinned = append(pinned, keep, offs) // until the kernel has copied them
	return append(le.AppendUint32(nil, cmd), td...)
}

var pinned [][]byte

// handler answers a transaction; it returns the reply, or nil for none
// (one-way).
type handler func(c *conn, t *txn) *payload

// wait reads until a reply comes (want), handling transactions on the way
// with h, and the counts of nodes. It returns the reply, or nil with the
// error return (BR_DEAD_REPLY...). With want false it serves until a death
// notification, whose cookie it returns as the data.
func (c *conn) wait(want bool, h handler) (*txn, uint32) {
	var pending []byte
	for {
		in := c.talk(pending, true)
		pending = nil
		pinned = nil
		for len(in) > 0 {
			cmd := le.Uint32(in)
			n := 4 + int(cmd>>16&0x3fff)
			arg := in[4:n]
			in = in[n:]
			switch cmd {
			case brNoop, brTransactionComplete:
			case brIncrefs:
				pending = append(le.AppendUint32(pending, bcIncrefsDone), arg...)
			case brAcquire:
				pending = append(le.AppendUint32(pending, bcAcquireDone), arg...)
			case brRelease, brDecrefs:
			case brDeadReply, brFailedReply:
				return nil, cmd
			case brDeadBinder:
				pending = append(le.AppendUint32(pending, bcDeadBinderDone), arg...)
				c.talk(pending, false)
				return &txn{data: arg}, cmd
			case brTransaction, brReply:
				t := c.parse(arg)
				if cmd == brReply {
					if !want {
						fail("a reply nobody waited for")
					}
					c.talk(pending, false)
					return t, cmd
				}
				r := h(c, t)
				free := le.AppendUint64(le.AppendUint32(nil, bcFreeBuffer), t.buf)
				if t.flags&tfOneWay != 0 {
					pending = append(pending, free...)
					continue
				}
				// The reply goes first; then this thread waits for its
				// completion along with the rest.
				pending = append(append(pending, free...), txnCmd(bcReply, 0, 0, 0, r)...)
			}
		}
	}
}

func (c *conn) parse(td []byte) *txn {
	t := &txn{
		ptr: le.Uint64(td[0:]), cookie: le.Uint64(td[8:]),
		code: le.Uint32(td[16:]), flags: le.Uint32(td[20:]), pid: int32(le.Uint32(td[24:])),
		buf: le.Uint64(td[48:]),
	}
	size, nobj := le.Uint64(td[32:]), le.Uint64(td[40:])/8
	at := func(va uint64) []byte { return c.mem[uintptr(va)-c.base:] }
	t.data = append([]byte(nil), at(t.buf)[:size]...)
	offs := at(le.Uint64(td[56:]))
	for i := uint64(0); i < nobj; i++ {
		t.objs = append(t.objs, le.Uint64(offs[8*i:]))
	}
	return t
}

// call makes a call and waits for its reply, serving calls back meanwhile.
func (c *conn) call(handle, code uint32, p *payload, h handler) (*txn, uint32) {
	c.talk(txnCmd(bcTransaction, handle, code, 0, p), false)
	pinned = nil
	return c.wait(true, h)
}

func noCalls(c *conn, t *txn) *payload {
	fail("unexpected call %d", t.code)
	return nil
}

// manager keeps one object and gives it to whoever asks.
func manager() {
	c := open()
	ioctl(c.fd, binderSetContextMgr, 0)
	c.talk(le.AppendUint32(nil, bcEnterLooper), false)
	fmt.Println("ready")
	var kept []byte
	c.wait(false, func(c *conn, t *txn) *payload {
		switch t.code {
		case codeAdd:
			if len(t.objs) != 1 || le.Uint32(t.data[t.objs[0]:]) != typeHandle {
				fail("manager: add without a handle: %x", t.data)
			}
			kept = append([]byte(nil), t.data[t.objs[0]:t.objs[0]+24]...)
			// Hold it: the buffer lets go of its count when it is freed.
			h := le.Uint32(kept[8:])
			c.talk(le.AppendUint32(le.AppendUint32(nil, bcAcquire), h), false)
			return &payload{}
		case codeGet:
			return (&payload{}).obj(kept)
		}
		fail("manager: code %d", t.code)
		return nil
	})
}

// server registers its object and answers calls to it.
func server() {
	c := open()
	if _, e := c.call(0, codeAdd, (&payload{}).obj(obj(typeBinder, serverPtr, serverCookie)), noCalls); e != brReply {
		fail("server: add: %#x", e)
	}
	c.talk(le.AppendUint32(nil, bcEnterLooper), false)
	fmt.Println("ready")
	var order []string
	c.wait(false, func(c *conn, t *txn) *payload {
		if t.ptr != serverPtr || t.cookie != serverCookie {
			fail("server: call for %#x/%#x", t.ptr, t.cookie)
		}
		switch t.code {
		case codeEcho:
			r := (&payload{}).add([]byte(fmt.Sprintf("echo:%s pid %d", t.data[:bytes.IndexByte(t.data, 0)], t.pid)))
			for _, o := range t.objs {
				if le.Uint32(t.data[o:]) != typeFD {
					fail("server: echo with %#x", le.Uint32(t.data[o:]))
				}
				fd := int(le.Uint32(t.data[o+8:]))
				b := make([]byte, 64)
				n, err := unix.Read(fd, b)
				must(err)
				unix.Close(fd)
				r.add([]byte("|" + string(b[:n])))
			}
			return r
		case codeCallback:
			h := le.Uint32(t.data[t.objs[0]+8:])
			r, e := c.call(h, codeEcho, (&payload{}).add([]byte("from server\x00")), noCalls)
			if e != brReply {
				fail("server: callback: %#x", e)
			}
			return (&payload{}).add(append([]byte("callback said "), r.data...))
		case codeOneway:
			order = append(order, string(t.data))
			return nil
		case codeOrder:
			return (&payload{}).add([]byte(strings.Join(order, ",")))
		case codePing:
			h := le.Uint32(t.data[t.objs[0]+8:])
			c.talk(txnCmd(bcTransaction, h, codeEcho, tfOneWay, (&payload{}).add([]byte("ping"))), false)
			return &payload{}
		case codeIsMine:
			o := t.data[t.objs[0]:]
			mine := le.Uint32(o) == typeBinder && le.Uint64(o[8:]) == serverPtr && le.Uint64(o[16:]) == serverCookie
			return (&payload{}).add([]byte(fmt.Sprint(mine)))
		}
		fail("server: code %d", t.code)
		return nil
	})
}

func start(role string) (*exec.Cmd, *bufio.Reader) {
	cmd := exec.Command("/proc/self/exe", "-"+role)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	must(err)
	must(cmd.Start())
	r := bufio.NewReader(out)
	line, err := r.ReadString('\n')
	if err != nil || line != "ready\n" {
		fail("%s: %q %v", role, line, err)
	}
	return cmd, r
}

func client() {
	go func() {
		time.Sleep(60 * time.Second)
		fail("timed out")
	}()
	mgr, _ := start("manager")
	defer mgr.Process.Kill()
	srv, _ := start("server")
	defer srv.Process.Kill()

	c := open()
	r, e := c.call(0, codeGet, nil, noCalls)
	if e != brReply || len(r.objs) != 1 || le.Uint32(r.data[r.objs[0]:]) != typeHandle {
		fail("get: %#x %+v", e, r)
	}
	h := le.Uint32(r.data[r.objs[0]+8:])
	c.talk(le.AppendUint32(le.AppendUint32(nil, bcAcquire), h), false)
	c.talk(le.AppendUint64(le.AppendUint32(nil, bcFreeBuffer), r.buf), false)

	// Data, the sender's pid and a file.
	var p [2]int
	must(unix.Pipe(p[:]))
	unix.Write(p[1], []byte("piped"))
	unix.Close(p[1])
	r, e = c.call(h, codeEcho, (&payload{}).add([]byte("hello\x00\x00\x00")).obj(obj(typeFD, uint64(p[0]), 0)), noCalls)
	want := fmt.Sprintf("echo:hello pid %d|piped", os.Getpid())
	if e != brReply || string(r.data) != want {
		fail("echo: %#x %q, want %q", e, r.data, want)
	}
	unix.Close(p[0])

	// The server's own object comes back to it as itself.
	r, e = c.call(h, codeIsMine, (&payload{}).obj(obj(typeHandle, uint64(h), 0)), noCalls)
	if e != brReply || string(r.data) != "true" {
		fail("is mine: %#x %q", e, r.data)
	}

	// A call back while this thread waits: it comes to this thread.
	r, e = c.call(h, codeCallback, (&payload{}).obj(obj(typeBinder, clientPtr, clientCookie)), func(c *conn, t *txn) *payload {
		if t.ptr != clientPtr || t.code != codeEcho {
			fail("callback: %#x code %d", t.ptr, t.code)
		}
		return (&payload{}).add([]byte("hi " + string(bytes.TrimRight(t.data, "\x00"))))
	})
	if e != brReply || string(r.data) != "callback said hi from server" {
		fail("callback: %#x %q", e, r.data)
	}

	// One-way calls arrive in order.
	var cmds []byte
	for i := range 5 {
		cmds = append(cmds, txnCmd(bcTransaction, h, codeOneway, tfOneWay, (&payload{}).add([]byte(fmt.Sprint(i))))...)
	}
	c.talk(cmds, false)
	pinned = nil
	// They are not ordered with calls that wait: ask until all have come.
	for range 1000 {
		r, e = c.call(h, codeOrder, nil, noCalls)
		if e != brReply || strings.Count(string(r.data), ",") == 4 {
			break
		}
		c.talk(le.AppendUint64(le.AppendUint32(nil, bcFreeBuffer), r.buf), false)
	}
	if e != brReply || string(r.data) != "0,1,2,3,4" {
		fail("one-way order: %#x %q", e, r.data)
	}

	// A looper thread that reads the completion of its one-way call reads
	// only that; a call to its process waits for the next read, as in Linux.
	// libbinder leaves what follows the completion unread, and would run the
	// call inside the next call it makes.
	c.talk(le.AppendUint32(nil, bcEnterLooper), false)
	r, e = c.call(h, codePing, (&payload{}).obj(obj(typeBinder, clientPtr, clientCookie)), noCalls)
	if e != brReply {
		fail("ping: %#x", e)
	}
	c.talk(le.AppendUint64(le.AppendUint32(nil, bcFreeBuffer), r.buf), false)
	in := c.talk(txnCmd(bcTransaction, h, codeOneway, tfOneWay, (&payload{}).add([]byte("x"))), true)
	pinned = nil
	var got []uint32
	for len(in) > 0 {
		cmd := le.Uint32(in)
		got = append(got, cmd)
		in = in[4+int(cmd>>16&0x3fff):]
	}
	if len(got) != 2 || got[0] != brNoop || got[1] != brTransactionComplete {
		fail("read after a one-way call: %#x", got)
	}
	for ping := false; !ping; {
		in = c.talk(nil, true)
		for len(in) > 0 {
			cmd := le.Uint32(in)
			arg := in[4 : 4+int(cmd>>16&0x3fff)]
			in = in[len(arg)+4:]
			switch cmd {
			case brIncrefs:
				c.talk(append(le.AppendUint32(nil, bcIncrefsDone), arg...), false)
			case brAcquire:
				c.talk(append(le.AppendUint32(nil, bcAcquireDone), arg...), false)
			case brTransaction:
				t := c.parse(arg)
				if t.code != codeEcho || string(t.data) != "ping" {
					fail("ping: code %d %q", t.code, t.data)
				}
				c.talk(le.AppendUint64(le.AppendUint32(nil, bcFreeBuffer), t.buf), false)
				ping = true
			}
		}
	}

	// The server dies: the death notification comes to a looper thread,
	// and a call fails.
	cmd := le.AppendUint32(nil, bcEnterLooper)
	cmd = le.AppendUint32(cmd, bcRequestDeath)
	cmd = le.AppendUint32(cmd, h)
	cmd = le.AppendUint64(cmd, 0xdead)
	c.talk(cmd, false)
	srv.Process.Signal(syscall.SIGKILL)
	srv.Wait()
	d, e := c.wait(false, noCalls)
	if e != brDeadBinder || le.Uint64(d.data) != 0xdead {
		fail("death: %#x %+v", e, d)
	}
	if _, e = c.call(h, codeEcho, (&payload{}).add([]byte("x\x00")), noCalls); e != brDeadReply {
		fail("call to the dead: %#x", e)
	}
	// A call that fails with commands after it in the same write: all of
	// them are consumed (talk checks), and the failure is read. libbinder
	// aborts on a write that succeeds with commands left over.
	cmd = txnCmd(bcTransaction, h, codeEcho, 0, (&payload{}).add([]byte("x\x00")))
	cmd = le.AppendUint32(cmd, bcEnterLooper)
	c.talk(cmd, false)
	if _, e = c.wait(true, noCalls); e != brDeadReply {
		fail("call to the dead, commands after it: %#x", e)
	}
	fmt.Println("ok")
}

func main() {
	switch {
	case len(os.Args) > 1 && os.Args[1] == "-manager":
		manager()
	case len(os.Args) > 1 && os.Args[1] == "-server":
		server()
	case len(os.Args) > 1 && os.Args[1] == "-selinux":
		checkSELinux()
	case len(os.Args) > 1 && os.Args[1] == "-android":
		checkAndroid()
	case len(os.Args) > 1 && os.Args[1] == "-bpf":
		checkBpf()
	case len(os.Args) > 1 && os.Args[1] == "-sleep":
		time.Sleep(time.Minute)
	case len(os.Args) > 1 && os.Args[1] == "-cgmaker":
		cgMaker()
	case len(os.Args) > 1 && os.Args[1] == "-label":
		label()
	default:
		client()
	}
}

func must(err error) {
	if err != nil {
		fail("%v", err)
	}
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "binder: "+format+"\n", args...)
	os.Exit(1)
}

// checkSELinux looks at the permissive SELinux that comes with binder.
func checkSELinux() {
	var st unix.Statfs_t
	must(unix.Statfs("/sys/fs/selinux", &st))
	if uint32(st.Type) != 0xf97cff8c {
		fail("selinuxfs magic %#x", st.Type)
	}
	b, err := os.ReadFile("/sys/fs/selinux/enforce")
	must(err)
	if string(b) != "0" {
		fail("enforce %q", b)
	}
	fd, err := unix.Open("/sys/fs/selinux/status", unix.O_RDONLY, 0)
	must(err)
	page, err := unix.Mmap(fd, 0, 4096, unix.PROT_READ, unix.MAP_SHARED)
	must(err)
	if v := le.Uint32(page); v != 1 {
		fail("status version %d", v)
	}
	f, err := os.OpenFile("/sys/fs/selinux/access", os.O_RDWR, 0)
	must(err)
	_, err = f.WriteString("u:r:su:s0 u:object_r:system_file:s0 7 1")
	must(err)
	b = make([]byte, 128)
	n, err := f.Read(b)
	must(err)
	if !strings.HasPrefix(string(b[:n]), "ffffffff ffffffff ") {
		fail("access %q", b[:n])
	}
	b, err = os.ReadFile("/proc/self/attr/current")
	must(err)
	if string(b) != "u:r:kernel:s0\x00" {
		fail("label %q", b)
	}
	must(os.WriteFile("/proc/self/attr/current", []byte("u:r:init:s0"), 0))
	must(os.WriteFile("/proc/self/attr/exec", []byte("u:r:shell:s0"), 0))
	out, err := exec.Command("/proc/self/exe", "-label").Output()
	must(err)
	if string(out) != "u:r:shell:s0\x00u:r:init:s0\x00" {
		fail("label after exec %q", out)
	}
	fmt.Println("ok")
}

// label prints the labels of this process: current and the one before exec.
func label() {
	for _, f := range []string{"current", "prev"} {
		b, err := os.ReadFile("/proc/self/attr/" + f)
		must(err)
		os.Stdout.Write(b)
	}
}

// checkAndroid looks at the rest of what comes with binder for Android's
// init, in a privileged container: /dev/kmsg, sysctls that take writes,
// bind mounts, a mount namespace of one's own and the uevent socket.
func checkAndroid() {
	f, err := os.OpenFile("/dev/kmsg", os.O_RDWR, 0)
	must(err)
	_, err = f.WriteString("<3>test: hello")
	must(err)
	b := make([]byte, 256)
	n, err := f.Read(b)
	must(err)
	if !strings.HasPrefix(string(b[:n]), "3,0,") || !strings.HasSuffix(string(b[:n]), ";test: hello\n") {
		fail("kmsg %q", b[:n])
	}
	f.Close()

	must(os.WriteFile("/proc/sys/kernel/kptr_restrict", []byte("2\n"), 0))
	if b, err := os.ReadFile("/proc/sys/kernel/kptr_restrict"); err != nil || string(b) != "2\n" {
		fail("kptr_restrict %q %v", b, err)
	}

	must(os.MkdirAll("/tmp/src/sub", 0o755))
	must(os.WriteFile("/tmp/src/sub/f", []byte("bound"), 0o644))
	must(os.MkdirAll("/tmp/a", 0o755))
	must(os.MkdirAll("/tmp/b", 0o755))
	must(unix.Mount("/tmp/src", "/tmp/a", "", unix.MS_BIND|unix.MS_REC, ""))
	must(unix.Mount("/tmp/src", "/tmp/b", "", unix.MS_BIND, ""))
	if b, err := os.ReadFile("/tmp/a/sub/f"); err != nil || string(b) != "bound" {
		fail("bind %q %v", b, err)
	}
	must(unix.Unmount("/tmp/b", 0))
	if _, err := os.Stat("/tmp/b/sub"); err == nil {
		fail("/tmp/b still bound")
	}
	if _, err := os.Stat("/tmp/a/sub"); err != nil {
		fail("/tmp/a unbound with /tmp/b: %v", err)
	}
	must(unix.Unshare(unix.CLONE_NEWNS))

	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, unix.NETLINK_KOBJECT_UEVENT)
	must(err)
	must(unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, 256<<10))
	if v, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF); err != nil || v != 512<<10 {
		fail("uevent socket SO_RCVBUF %d %v", v, err)
	}
	must(unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK, Groups: 1}))
	unix.Close(fd)

	// ashmem: a region named and sized, mapped twice, the same memory.
	fd, err = unix.Open("/dev/ashmem", unix.O_RDWR, 0)
	must(err)
	name := append([]byte("test region"), 0)
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), 0x41007701, uintptr(unsafe.Pointer(&name[0]))); e != 0 {
		fail("ASHMEM_SET_NAME: %v", e)
	}
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), 0x40087703, 8192); e != 0 {
		fail("ASHMEM_SET_SIZE: %v", e)
	}
	if n, _, _ := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), 0x7704, 0); n != 8192 {
		fail("ASHMEM_GET_SIZE: %d", n)
	}
	m1, err := unix.Mmap(fd, 0, 8192, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	must(err)
	m2, err := unix.Mmap(fd, 0, 8192, unix.PROT_READ, unix.MAP_SHARED)
	must(err)
	copy(m1[5000:], "shared")
	if string(m2[5000:5006]) != "shared" {
		fail("ashmem mappings differ: %q", m2[5000:5006])
	}
	var st, dev unix.Stat_t
	must(unix.Fstat(fd, &st))
	must(unix.Stat("/dev/ashmem", &dev))
	if st.Rdev != dev.Rdev {
		fail("ashmem rdev %#x, /dev/ashmem %#x", st.Rdev, dev.Rdev)
	}

	// cgroups that hold processes: init stops a service by its cgroup.
	g := "/sys/fs/cgroup/uid_9/pid_9"
	must(os.MkdirAll(g, 0o755))
	child := exec.Command("/proc/self/exe", "-sleep")
	must(child.Start())
	must(os.WriteFile(g+"/cgroup.procs", []byte(fmt.Sprint(child.Process.Pid)), 0))
	if b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", child.Process.Pid)); string(b) != "0::/uid_9/pid_9\n" {
		fail("cgroup of the child: %q", b)
	}
	if b, _ := os.ReadFile(g + "/cgroup.procs"); strings.TrimSpace(string(b)) != fmt.Sprint(child.Process.Pid) {
		fail("cgroup.procs: %q", b)
	}
	if err := unix.Rmdir(g); err != unix.EBUSY {
		fail("rmdir of a cgroup in use: %v", err)
	}
	must(os.WriteFile(g+"/cgroup.kill", []byte("1"), 0))
	if err := child.Wait(); err == nil || !strings.Contains(err.Error(), "killed") {
		fail("cgroup.kill: %v", err)
	}
	must(unix.Rmdir(g))

	// A cgroup is made by whoever may write its parent, and is its maker's
	// (system_server makes those of apps below the cgroup init gave it).
	must(os.Mkdir("/sys/fs/cgroup/sys0", 0o755))
	must(os.Chown("/sys/fs/cgroup/sys0", 1000, 1000))
	maker := exec.Command("/proc/self/exe", "-cgmaker")
	maker.Stderr = os.Stderr
	maker.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 1000, Gid: 1000}}
	must(maker.Run())
	must(unix.Rmdir("/sys/fs/cgroup/sys0"))

	// iptables' tables (held, not applied).
	nf, err := unix.Socket(unix.AF_INET, unix.SOCK_RAW, unix.IPPROTO_RAW)
	must(err)
	info := make([]byte, 84)
	copy(info, "filter")
	l := uint32(len(info))
	if _, _, e := unix.Syscall6(unix.SYS_GETSOCKOPT, uintptr(nf), 0, 64, uintptr(unsafe.Pointer(&info[0])), uintptr(unsafe.Pointer(&l)), 0); e != 0 {
		fail("IPT_SO_GET_INFO: %v", e)
	}
	if hooks, entries := le.Uint32(info[32:]), le.Uint32(info[76:]); hooks != 0b01110 || entries != 4 {
		fail("filter: hooks %#b, %d entries", hooks, entries)
	}
	fmt.Println("ok")
}

// bpf makes a bpf(2) call with attr.
func bpf(cmd int, attr []byte) (int, error) {
	r, _, e := unix.Syscall(unix.SYS_BPF, uintptr(cmd), uintptr(unsafe.Pointer(&attr[0])), uintptr(len(attr)))
	runtime.KeepAlive(attr)
	if e != 0 {
		return -1, e
	}
	return int(r), nil
}

func ptr(b []byte) uint64 { return uint64(uintptr(unsafe.Pointer(&b[0]))) }

// checkBpf uses maps and programs as Android's bpfloader and netd do.
func checkBpf() {
	mapAttr := func(typ, key, val, max uint32) []byte {
		a := make([]byte, 72)
		le.PutUint32(a[0:], typ)
		le.PutUint32(a[4:], key)
		le.PutUint32(a[8:], val)
		le.PutUint32(a[12:], max)
		return a
	}
	elem := func(fd int, key, val []byte, flags uint64) []byte {
		a := make([]byte, 32)
		le.PutUint32(a[0:], uint32(fd))
		le.PutUint64(a[8:], ptr(key))
		if val != nil {
			le.PutUint64(a[16:], ptr(val))
		}
		le.PutUint64(a[24:], flags)
		return a
	}
	hash, err := bpf(0, mapAttr(1, 4, 8, 2))
	must(err)
	k1, k2, k3 := []byte{1, 0, 0, 0}, []byte{2, 0, 0, 0}, []byte{3, 0, 0, 0}
	v := []byte("12345678")
	_, err = bpf(2, elem(hash, k1, v, 0))
	must(err)
	_, err = bpf(2, elem(hash, k2, v, 0))
	must(err)
	if _, err = bpf(2, elem(hash, k3, v, 0)); err != unix.E2BIG {
		fail("update of a full map: %v", err)
	}
	if _, err = bpf(2, elem(hash, k1, v, 1)); err != unix.EEXIST {
		fail("BPF_NOEXIST of a key that is there: %v", err)
	}
	got := make([]byte, 8)
	_, err = bpf(1, elem(hash, k1, got, 0))
	must(err)
	if string(got) != "12345678" {
		fail("lookup %q", got)
	}
	next := make([]byte, 4)
	_, err = bpf(4, elem(hash, k1, next, 0))
	must(err)
	if next[0] != 2 {
		fail("next key %v", next)
	}
	if _, err = bpf(4, elem(hash, k2, next, 0)); err != unix.ENOENT {
		fail("next key after the last: %v", err)
	}
	_, err = bpf(3, elem(hash, k1, nil, 0))
	must(err)
	if _, err = bpf(1, elem(hash, k1, got, 0)); err != unix.ENOENT {
		fail("lookup after delete: %v", err)
	}

	array, err := bpf(0, mapAttr(2, 4, 8, 4))
	must(err)
	got = []byte("xxxxxxxx")
	_, err = bpf(1, elem(array, k3, got, 0))
	must(err)
	if string(got) != "\x00\x00\x00\x00\x00\x00\x00\x00" {
		fail("array element not zero: %q", got)
	}

	devmap, err := bpf(0, mapAttr(25, 4, 4, 64))
	must(err)
	info := make([]byte, 88)
	a := make([]byte, 16)
	le.PutUint32(a[0:], uint32(devmap))
	le.PutUint32(a[4:], uint32(len(info)))
	le.PutUint64(a[8:], ptr(info))
	_, err = bpf(15, a)
	must(err)
	if typ, flags := le.Uint32(info[0:]), le.Uint32(info[20:]); typ != 25 || flags&0x80 == 0 {
		fail("devmap info: type %d flags %#x", typ, flags)
	}

	must(os.MkdirAll("/tmp/bpf", 0o755))
	must(unix.Mount("bpf", "/tmp/bpf", "bpf", 0, ""))
	var st unix.Statfs_t
	must(unix.Statfs("/tmp/bpf", &st))
	if uint32(st.Type) != 0xcafe4a11 {
		fail("bpffs magic %#x", st.Type)
	}
	path := append([]byte("/tmp/bpf/map_hash"), 0)
	pin := make([]byte, 16)
	le.PutUint64(pin[0:], ptr(path))
	le.PutUint32(pin[8:], uint32(hash))
	_, err = bpf(6, pin)
	must(err)
	if _, err = bpf(6, pin); err != unix.EEXIST {
		fail("pin again: %v", err)
	}
	again, err := bpf(7, pin)
	must(err)
	_, err = bpf(1, elem(again, k2, got, 0))
	must(err)
	if string(got) != "12345678" {
		fail("lookup through the pinned map %q", got)
	}
	// netd's bpfLock: an OFD lock on a map's descriptor, with the map's ID
	// as its offset in the inode that bpf files share, excludes one on
	// another descriptor of the map, and not one on another map.
	ofd := func(fd int, typ int16, id int64) error {
		return unix.FcntlFlock(uintptr(fd), unix.F_OFD_SETLK, &unix.Flock_t{Type: typ, Whence: 0, Start: id, Len: 1})
	}
	must(ofd(hash, unix.F_WRLCK, 1))
	if err := ofd(again, unix.F_RDLCK, 1); err != unix.EAGAIN {
		fail("a second lock of the map: %v", err)
	}
	must(ofd(array, unix.F_WRLCK, 2))
	must(ofd(hash, unix.F_UNLCK, 1))
	must(ofd(again, unix.F_RDLCK, 1))

	insns := make([]byte, 16) // r0 = 0; exit
	insns[0], insns[8] = 0xb7, 0x95
	license := append([]byte("Apache 2.0"), 0)
	load := make([]byte, 80)
	le.PutUint32(load[0:], 8) // BPF_PROG_TYPE_CGROUP_SKB
	le.PutUint32(load[4:], 2)
	le.PutUint64(load[8:], ptr(insns))
	le.PutUint64(load[16:], ptr(license))
	prog, err := bpf(5, load)
	must(err)
	cg, err := unix.Open("/sys/fs/cgroup", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	must(err)
	attach := make([]byte, 20)
	le.PutUint32(attach[0:], uint32(cg))
	le.PutUint32(attach[4:], uint32(prog))
	le.PutUint32(attach[8:], 1) // BPF_CGROUP_INET_EGRESS
	_, err = bpf(8, attach)
	must(err)
	ids := make([]byte, 16)
	q := make([]byte, 40)
	le.PutUint32(q[0:], uint32(cg))
	le.PutUint32(q[4:], 1)
	le.PutUint64(q[16:], ptr(ids))
	le.PutUint32(q[24:], 4)
	_, err = bpf(16, q)
	must(err)
	if n := le.Uint32(q[24:]); n != 1 || le.Uint32(ids) == 0 {
		fail("query: %d programs, %v", n, ids)
	}
	fmt.Println("ok")
}

// cgMaker, as uid 1000, makes a cgroup below one it owns, not below the
// root's.
func cgMaker() {
	if err := unix.Mkdir("/sys/fs/cgroup/uid_1", 0o755); err != unix.EACCES {
		fail("cgroup below root's: %v", err)
	}
	g := "/sys/fs/cgroup/sys0/uid_90000"
	must(unix.Mkdir(g, 0o755))
	for _, f := range []string{g, g + "/cgroup.procs"} {
		var st unix.Stat_t
		must(unix.Stat(f, &st))
		if st.Uid != 1000 || st.Gid != 1000 {
			fail("%s is %d:%d", f, st.Uid, st.Gid)
		}
	}
	must(unix.Rmdir(g))
}
