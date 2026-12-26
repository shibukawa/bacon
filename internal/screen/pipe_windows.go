package screen

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"

	"github.com/shibukawa/bacon/internal/lockdown"
)

// The protocol over a named pipe, \\.\pipe\NAME, that only the user's
// processes can open (and not those of other containers). Each message is a
// header (its ID, the length of its data, and a handle, or 0) and the data.
// A viewer connects and sends msgHello; the screen answers with msgMode and
// then sends frames.
//
// The handle of msgBuffer is a buffer's section, read-only, in the screen's
// process: a copy for that viewer, which the viewer duplicates into its own
// (it opens the process at the other end of the pipe) and then gives back
// with msgTaken. The screen's process is a container's, confined: it may not
// open the viewer's, but the viewer may open it.

const headerSize = 16

func pipeName(name string) string { return `\\.\pipe\` + name }

// pipeMsg is a message: its ID, data, and the handle it carries.
type pipeMsg struct {
	id     int32
	data   []byte
	handle windows.Handle
}

func writeMsg(w io.Writer, m pipeMsg) error {
	b := make([]byte, headerSize+len(m.data))
	le.PutUint32(b[0:], uint32(m.id))
	le.PutUint32(b[4:], uint32(len(m.data)))
	le.PutUint64(b[8:], uint64(m.handle))
	copy(b[headerSize:], m.data)
	_, err := w.Write(b)
	return err
}

func readMsg(r io.Reader) (pipeMsg, error) {
	var h [headerSize]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return pipeMsg{}, err
	}
	n := le.Uint32(h[4:])
	if n > maxMsg {
		return pipeMsg{}, fmt.Errorf("screen: message of %d bytes", n)
	}
	m := pipeMsg{id: int32(le.Uint32(h[0:])), data: make([]byte, n), handle: windows.Handle(le.Uint64(h[8:]))}
	_, err := io.ReadFull(r, m.data)
	return m, err
}

const maxMsg = 64 << 10

// msgTaken (viewer -> screen, this transport's): the viewer has the handle
// (u64 data) of a msgBuffer, which the screen closes.
const msgTaken = 100

const (
	sectionQuery   = 0x1
	sectionMapRead = 0x4
)

// sendQueue is how many messages a viewer may be behind before it is left
// behind (a viewer that does not read).
const sendQueue = 256

func (b *Buffer) machPort() uint32 { return 0 }

// outQueue is what goes to a viewer, in order, for its writer.
type outQueue struct {
	mu     sync.Mutex
	c      chan pipeMsg
	closed bool
	lent   map[windows.Handle]bool // copies of sections that the viewer has yet to take
}

// put queues m; the queue ends after bye, or when the viewer is too far
// behind (it does not read).
func (q *outQueue) put(m pipeMsg) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		if m.handle != 0 {
			windows.CloseHandle(m.handle)
		}
		return errors.New("screen: viewer gone")
	}
	if m.handle != 0 {
		q.lent[m.handle] = true
	}
	select {
	case q.c <- m:
		if m.id == msgBye {
			q.closed = true
			close(q.c)
		}
		return nil
	default:
		q.closed = true
		close(q.c)
		return errors.New("screen: viewer does not read")
	}
}

// giveBack closes the copy of a section that the viewer took.
func (q *outQueue) giveBack(h windows.Handle) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.lent[h] {
		delete(q.lent, h)
		windows.CloseHandle(h)
	}
}

// giveBackAll closes the copies that the viewer did not take: it is gone.
func (q *outQueue) giveBackAll() {
	q.mu.Lock()
	defer q.mu.Unlock()
	for h := range q.lent {
		windows.CloseHandle(h)
	}
	q.lent = map[windows.Handle]bool{}
}

func (q *outQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.closed {
		q.closed = true
		close(q.c)
	}
}

// Listen makes the screen findable by viewers under name (ServiceName).
func (s *Server) Listen(name string) error {
	sddl, err := lockdown.PipeSecurity()
	if err != nil {
		return err
	}
	l, err := winio.ListenPipe(pipeName(name), &winio.PipeConfig{
		SecurityDescriptor: sddl,
		InputBufferSize:    maxMsg,
		OutputBufferSize:   maxMsg,
	})
	if err != nil {
		return fmt.Errorf("screen: listen %s: %w", name, err)
	}
	done := make(chan struct{})
	s.mu.Lock()
	s.stop = func() {
		close(done)
		l.Close()
	}
	s.mu.Unlock()
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				select {
				case <-done:
					return
				default:
				}
				if errors.Is(err, winio.ErrPipeListenerClosed) {
					return
				}
				continue
			}
			go s.serveViewer(conn, done)
		}
	}()
	return nil
}

// serveViewer answers the hello of a viewer, then sends it the frames and
// reads its messages.
func (s *Server) serveViewer(conn net.Conn, done chan struct{}) {
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	m, err := readMsg(conn)
	if err != nil || m.id != msgHello {
		conn.Close()
		return
	}
	conn.SetReadDeadline(time.Time{})
	conn.SetWriteDeadline(time.Now().Add(time.Second))
	if err := writeMsg(conn, pipeMsg{id: msgMode, data: s.modeData()}); err != nil {
		conn.Close()
		return
	}
	q := &outQueue{c: make(chan pipeMsg, sendQueue), lent: map[windows.Handle]bool{}}
	v := &viewer{send: func(id int32, data []byte, b *Buffer) error {
		m := pipeMsg{id: id, data: data}
		if b != nil {
			self := windows.CurrentProcess()
			switch {
			case b.gpu != nil:
				// The viewer's copy of the GPU's memory, which it imports.
				if err := windows.DuplicateHandle(self, b.gpu.handle, self, &m.handle, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
					return err
				}
				m.data = append(m.data[:16:16], gpuInfo(b)...)
			case b.section == 0:
				return errors.New("screen: buffer freed")
			default:
				// The viewer's copy, read-only, until it says that it has it.
				if err := windows.DuplicateHandle(self, windows.Handle(b.section), self, &m.handle, sectionQuery|sectionMapRead, false, 0); err != nil {
					return err
				}
			}
		}
		return q.put(m)
	}}
	if !s.addViewer(v) {
		writeMsg(conn, pipeMsg{id: msgBye})
		conn.Close()
		return
	}
	// The writer: the queue in order, until bye or an error.
	go func() {
		defer conn.Close()
		for m := range q.c {
			conn.SetWriteDeadline(time.Now().Add(time.Second))
			if writeMsg(conn, m) != nil || m.id == msgBye {
				return
			}
		}
	}()
	defer func() {
		s.removeViewer(v)
		q.close()
		q.giveBackAll()
	}()
	for {
		m, err := readMsg(conn)
		if err != nil {
			return
		}
		select {
		case <-done:
			return
		default:
		}
		if m.id == msgTaken {
			if len(m.data) >= 8 {
				q.giveBack(windows.Handle(le.Uint64(m.data)))
			}
			continue
		}
		s.received(v, m.id, m.data)
		if m.id == msgBye {
			return
		}
	}
}

// Client is a viewer's connection to a screen.
type Client struct {
	Mode     Mode
	Rotation int      // how the device was turned when it connected (Rotated tells changes)
	Location Location // where the device was when it connected (Located tells changes)
	conn     net.Conn
	wmu      sync.Mutex
	screen   windows.Handle // the screen's process, which has the sections
}

// Dial connects to the screen of name.
func Dial(name string) (*Client, error) {
	timeout := 2 * time.Second
	conn, err := winio.DialPipe(pipeName(name), &timeout)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return nil, ErrNoScreen
		}
		return nil, fmt.Errorf("screen %s: %w", name, err)
	}
	var hello [4]byte
	le.PutUint32(hello[:], protocolVersion)
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := writeMsg(conn, pipeMsg{id: msgHello, data: hello[:]}); err != nil {
		conn.Close()
		return nil, fmt.Errorf("screen %s: %w", name, err)
	}
	m, err := readMsg(conn)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("screen %s: %w", name, err)
	}
	mode, ok := getMode(m.data)
	if m.id != msgMode || !ok {
		conn.Close()
		if m.id == msgBye {
			return nil, ErrNoScreen
		}
		return nil, fmt.Errorf("screen %s: bad answer %d", name, m.id)
	}
	conn.SetDeadline(time.Time{})
	// The process at the other end of the pipe, not one that a message
	// names.
	var pid uint32
	if f, ok := conn.(interface{ Fd() uintptr }); ok {
		windows.GetNamedPipeServerProcessId(windows.Handle(f.Fd()), &pid)
	}
	proc, err := windows.OpenProcess(windows.PROCESS_DUP_HANDLE, false, pid)
	if pid == 0 || err != nil {
		conn.Close()
		return nil, fmt.Errorf("screen %s: the screen's process: %v", name, err)
	}
	c := &Client{Mode: mode, conn: conn, screen: proc}
	if len(m.data) >= 20 {
		c.Rotation = int(le.Uint32(m.data[16:])) & 3
	}
	if l, ok := getLocation(m.data[min(len(m.data), 20):]); ok {
		c.Location = l
	}
	return c, nil
}

// Next waits for what the screen sends: Added, Show, Forget, Rotated, or
// Closed at the end.
func (c *Client) Next() any {
	for {
		m, err := readMsg(c.conn)
		if err != nil {
			return Closed{}
		}
		switch m.id {
		case msgBuffer:
			if len(m.data) < 16 || m.handle == 0 {
				break
			}
			var mine windows.Handle
			a := Added{ID: le.Uint32(m.data), Width: le.Uint32(m.data[4:]), Height: le.Uint32(m.data[8:]), Pitch: le.Uint32(m.data[12:])}
			if g := parseGPUInfo(m.data[16:], 0); g != nil {
				err := windows.DuplicateHandle(c.screen, m.handle, windows.CurrentProcess(), &mine, 0, false, windows.DUPLICATE_SAME_ACCESS)
				c.send(msgTaken, le.AppendUint64(nil, uint64(m.handle)))
				if err != nil {
					continue
				}
				g.Handle = uintptr(mine)
				a.GPU = g
				return a
			}
			err := windows.DuplicateHandle(c.screen, m.handle, windows.CurrentProcess(), &mine, sectionQuery|sectionMapRead, false, 0)
			c.send(msgTaken, le.AppendUint64(nil, uint64(m.handle)))
			if err != nil {
				continue
			}
			view, err := windows.MapViewOfFile(mine, windows.FILE_MAP_READ, 0, 0, 0)
			windows.CloseHandle(mine) // the view keeps the section
			if err != nil {
				continue
			}
			a.Surface = view
			return a
		case msgShow:
			if sh, ok := getShow(m.data); ok {
				return sh
			}
		case msgFree:
			if len(m.data) >= 4 {
				return Forget{ID: le.Uint32(m.data)}
			}
		case msgRotate:
			if len(m.data) >= 4 {
				return Rotated{Rotation: int(le.Uint32(m.data)) & 3}
			}
		case msgLocation:
			if l, ok := getLocation(m.data); ok {
				return Located{l}
			}
		case msgIME:
			if m, ok := getIME(m.data); ok {
				return m
			}
		case msgBye:
			return Closed{}
		}
	}
}

func (c *Client) send(id int32, data []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.conn.SetWriteDeadline(time.Now().Add(time.Second))
	return writeMsg(c.conn, pipeMsg{id: id, data: data})
}

// Shown says that the frame seq is on the window.
func (c *Client) Shown(seq uint64) error {
	var d [8]byte
	le.PutUint64(d[:], seq)
	return c.send(msgShown, d[:])
}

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

// Close says goodbye.
func (c *Client) Close() {
	c.send(msgBye, nil)
	c.conn.Close()
	windows.CloseHandle(c.screen)
}
