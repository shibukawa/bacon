package screen

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// The protocol over a Unix socket of the abstract namespace, named after
// the screen (ServiceName): SOCK_SEQPACKET, one message per packet, its ID
// (u32) then its data, and the buffer of msgBuffer (a memfd) as SCM_RIGHTS.
// A viewer connects and sends msgHello; the screen answers with msgMode. An
// abstract socket needs no directory that both sides can reach (the
// container's process is confined by Landlock, which does not restrict
// those); either side checks that the other runs as the same user.

const maxMsg = 64 << 10

// sendTimeout is how long the screen waits for a viewer that does not read:
// it is then left behind.
const sendTimeout = 200 * time.Millisecond

func abstractAddr(name string) *unix.SockaddrUnix { return &unix.SockaddrUnix{Name: "@" + name} }

func timeval(d time.Duration) *unix.Timeval {
	tv := unix.NsecToTimeval(d.Nanoseconds())
	return &tv
}

// sameUser reports whether the peer of fd runs as this process's user.
func sameUser(fd int) bool {
	cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	return err == nil && int(cred.Uid) == os.Getuid()
}

func sendMsg(fd int, id int32, data []byte, files ...int) error {
	b := make([]byte, 4+len(data))
	le.PutUint32(b, uint32(id))
	copy(b[4:], data)
	var oob []byte
	if len(files) > 0 {
		oob = unix.UnixRights(files...)
	}
	for {
		err := unix.Sendmsg(fd, b, oob, nil, unix.MSG_NOSIGNAL)
		if err != unix.EINTR {
			return err
		}
	}
}

// recvMsg receives a message and the descriptors that came with it (closed
// on exec). io.EOF: the other side is gone.
func recvMsg(fd int, buf, oob []byte) (id int32, data []byte, files []int, err error) {
	for {
		n, oobn, _, _, err := unix.Recvmsg(fd, buf, oob, unix.MSG_CMSG_CLOEXEC)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return 0, nil, nil, err
		}
		if oobn > 0 {
			if cms, err := unix.ParseSocketControlMessage(oob[:oobn]); err == nil {
				for _, cm := range cms {
					if fds, err := unix.ParseUnixRights(&cm); err == nil {
						files = append(files, fds...)
					}
				}
			}
		}
		if n == 0 {
			closeAll(files)
			return 0, nil, nil, errClosed
		}
		if n < 4 {
			closeAll(files)
			continue
		}
		return int32(le.Uint32(buf)), buf[4:n], files, nil
	}
}

var errClosed = errors.New("screen: connection closed")

func closeAll(fds []int) {
	for _, fd := range fds {
		unix.Close(fd)
	}
}

// conn is a socket that another goroutine may shut down (to end a blocking
// read) while its owner may close it.
type conn struct {
	mu     sync.Mutex
	fd     int
	closed bool
}

func (c *conn) shutdown() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		unix.Shutdown(c.fd, unix.SHUT_RDWR)
	}
}

func (c *conn) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		unix.Close(c.fd)
	}
}

// Listen makes the screen findable by viewers under name (ServiceName).
func (s *Server) Listen(name string) error {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("screen: socket: %w", err)
	}
	if err := unix.Bind(fd, abstractAddr(name)); err != nil {
		unix.Close(fd)
		return fmt.Errorf("screen: listen on %s: %w", name, err)
	}
	if err := unix.Listen(fd, 8); err != nil {
		unix.Close(fd)
		return fmt.Errorf("screen: listen on %s: %w", name, err)
	}
	l := &conn{fd: fd}
	done := make(chan struct{})
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		unix.Close(fd)
		return errors.New("screen: closed")
	}
	s.stop = func() {
		close(done)
		l.shutdown() // ends the accept below
	}
	s.mu.Unlock()
	go func() {
		defer l.close()
		for {
			nfd, _, err := unix.Accept4(fd, unix.SOCK_CLOEXEC)
			select {
			case <-done:
				if err == nil {
					unix.Close(nfd)
				}
				return
			default:
			}
			if err != nil {
				if err == unix.EINTR || err == unix.ECONNABORTED {
					continue
				}
				time.Sleep(10 * time.Millisecond) // EMFILE and such: not a busy loop
				continue
			}
			go s.serveConn(&conn{fd: nfd}, done)
		}
	}()
	return nil
}

// serveConn serves a viewer that connected: its hello, then what it sends
// until it goes.
func (s *Server) serveConn(c *conn, done chan struct{}) {
	defer c.close()
	if !sameUser(c.fd) {
		return
	}
	unix.SetsockoptTimeval(c.fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, timeval(5*time.Second))
	unix.SetsockoptTimeval(c.fd, unix.SOL_SOCKET, unix.SO_SNDTIMEO, timeval(sendTimeout))
	buf, oob := make([]byte, maxMsg), make([]byte, unix.CmsgSpace(4*4))
	id, _, files, err := recvMsg(c.fd, buf, oob)
	closeAll(files)
	if err != nil || id != msgHello {
		return
	}
	unix.SetsockoptTimeval(c.fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{}) // no timeout
	if sendMsg(c.fd, msgMode, s.modeData()) != nil {
		return
	}
	v := &viewer{send: func(id int32, data []byte, b *Buffer) error {
		if b == nil {
			return sendMsg(c.fd, id, data)
		}
		if b.File == nil {
			return errors.New("screen: buffer freed")
		}
		return sendMsg(c.fd, id, data, int(b.File.Fd()))
	}}
	if !s.addViewer(v) {
		return
	}
	defer s.removeViewer(v) // before the socket is closed: nothing sends to it then
	ended := make(chan struct{})
	defer close(ended)
	go func() {
		select {
		case <-done:
			c.shutdown()
		case <-ended:
		}
	}()
	for {
		id, data, files, err := recvMsg(c.fd, buf, oob)
		if err != nil {
			return
		}
		closeAll(files)
		s.received(v, id, data)
		if id == msgBye {
			return
		}
	}
}

// Client is a viewer's connection to a screen.
type Client struct {
	Mode     Mode
	Rotation int      // how the device was turned when it connected (Rotated tells changes)
	Location Location // where the device was when it connected (Located tells changes)

	c      *conn
	gone   atomic.Bool
	buf    []byte
	oob    []byte
	sendMu sync.Mutex
}

// Dial connects to the screen of name.
func Dial(name string) (*Client, error) {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if err := unix.Connect(fd, abstractAddr(name)); err != nil {
		unix.Close(fd)
		if err == unix.ECONNREFUSED || err == unix.ENOENT {
			return nil, ErrNoScreen
		}
		return nil, fmt.Errorf("screen %s: %w", name, err)
	}
	if !sameUser(fd) {
		unix.Close(fd)
		return nil, fmt.Errorf("screen %s: served by another user", name)
	}
	unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_SNDTIMEO, timeval(time.Second))
	unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, timeval(5*time.Second))
	c := &Client{c: &conn{fd: fd}, buf: make([]byte, maxMsg), oob: make([]byte, unix.CmsgSpace(4*4))}
	if err := sendMsg(fd, msgHello, le.AppendUint32(nil, protocolVersion)); err != nil {
		c.c.close()
		return nil, fmt.Errorf("screen %s: %w", name, err)
	}
	id, data, files, err := recvMsg(fd, c.buf, c.oob)
	closeAll(files)
	if err != nil {
		c.c.close()
		return nil, fmt.Errorf("screen %s: %w", name, err)
	}
	mode, ok := getMode(data)
	if id != msgMode || !ok {
		c.c.close()
		return nil, fmt.Errorf("screen %s: bad answer %d", name, id)
	}
	c.Mode = mode
	if len(data) >= 20 {
		c.Rotation = int(le.Uint32(data[16:])) & 3
	}
	if l, ok := getLocation(data[min(len(data), 20):]); ok {
		c.Location = l
	}
	unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{})
	return c, nil
}

// Next waits for what the screen sends: Added, Show, Forget, Rotated, or
// Closed at the end. One goroutine calls it.
func (c *Client) Next() any {
	for {
		if c.gone.Load() {
			return Closed{}
		}
		id, data, files, err := recvMsg(c.c.fd, c.buf, c.oob)
		if err != nil {
			return Closed{}
		}
		switch id {
		case msgBuffer:
			if len(data) < 16 || len(files) != 1 {
				break
			}
			return Added{ID: le.Uint32(data), Width: le.Uint32(data[4:]), Height: le.Uint32(data[8:]), Pitch: le.Uint32(data[12:]), Surface: uintptr(files[0])}
		case msgShow:
			if sh, ok := getShow(data); ok {
				closeAll(files)
				return sh
			}
		case msgFree:
			if len(data) >= 4 {
				closeAll(files)
				return Forget{ID: le.Uint32(data)}
			}
		case msgRotate:
			if len(data) >= 4 {
				closeAll(files)
				return Rotated{Rotation: int(le.Uint32(data)) & 3}
			}
		case msgLocation:
			if l, ok := getLocation(data); ok {
				closeAll(files)
				return Located{l}
			}
		case msgIME:
			if m, ok := getIME(data); ok {
				closeAll(files)
				return m
			}
		case msgBye:
			closeAll(files)
			return Closed{}
		}
		closeAll(files)
	}
}

func (c *Client) send(id int32, data []byte) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if c.gone.Load() {
		return errClosed
	}
	return sendMsg(c.c.fd, id, data)
}

// Shown says that the frame seq is on the window.
func (c *Client) Shown(seq uint64) error { return c.send(msgShown, le.AppendUint64(nil, seq)) }

// Rotate asks for the device to be turned so (Rotation0...): the screen
// tells every viewer (Rotated).
func (c *Client) Rotate(rotation int) error {
	return c.send(msgRotate, le.AppendUint32(nil, uint32(rotation&3)))
}

// SetLocation asks for the device to be at l, or where the host is
// (l.Host): the screen tells every viewer (Located).
func (c *Client) SetLocation(l Location) error {
	return c.send(msgLocation, putLocation(nil, l))
}

// SendIME sends a message (its type, then its payload) to the input method
// in the device.
func (c *Client) SendIME(m []byte) error {
	return c.send(msgIME, m)
}

// Input sends input.
func (c *Client) Input(evs ...Event) error { return c.send(msgInput, putEvents(evs)) }

// Close says goodbye. A Next that waits returns Closed.
func (c *Client) Close() {
	c.send(msgBye, nil)
	c.sendMu.Lock()
	c.gone.Store(true)
	c.sendMu.Unlock()
	// A socket closed with messages unread (the frames of a client that
	// only sends, as bacon android key) resets its peer, whose reads then
	// fail before what was queued for it: the last key's release. So the
	// screen is told the end, and reads all first; its own end comes back.
	fd := c.c.fd
	unix.Shutdown(fd, unix.SHUT_WR)
	unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, timeval(time.Second))
	buf, oob := make([]byte, maxMsg), make([]byte, unix.CmsgSpace(4*4))
	for {
		_, _, files, err := recvMsg(fd, buf, oob)
		closeAll(files)
		if err != nil {
			break
		}
	}
	c.c.shutdown()
	c.c.close()
}

// The viewer's buffers are descriptors of memfds (Added.Surface), which
// Memory maps.
var mapped struct {
	sync.Mutex
	m map[uintptr][]byte
}

// Memory maps the buffer surface (once) and returns where and how long it
// is; the viewer only reads it.
func Memory(surface uintptr) (uintptr, uint64) {
	mapped.Lock()
	defer mapped.Unlock()
	if b, ok := mapped.m[surface]; ok {
		return uintptrOf(b), uint64(len(b))
	}
	// The end of a dma-buf (a GPU's buffer) is known by seeking only.
	size, err := unix.Seek(int(surface), 0, unix.SEEK_END)
	if err != nil || size <= 0 {
		return 0, 0
	}
	// Writable: Vulkan imports host memory that the GPU could write
	// (VK_EXT_external_memory_host), though nothing does.
	b, err := unix.Mmap(int(surface), 0, int(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return 0, 0
	}
	if mapped.m == nil {
		mapped.m = map[uintptr][]byte{}
	}
	mapped.m[surface] = b
	return uintptrOf(b), uint64(len(b))
}

// Release forgets a buffer of Added: its mapping and its descriptor.
func Release(surface uintptr) {
	mapped.Lock()
	if b, ok := mapped.m[surface]; ok {
		unix.Munmap(b)
		delete(mapped.m, surface)
	}
	mapped.Unlock()
	unix.Close(int(surface))
}
