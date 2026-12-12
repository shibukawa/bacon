//go:build windows

package kernel

import (
	"encoding/binary"
	"io"
	"strconv"
	"sync"

	. "github.com/shibukawa/tct/internal/linux"
	"github.com/shibukawa/tct/internal/vfs"
)

// termios flag bits.
const (
	tIGNCR   = 0x80
	tICRNL   = 0x100
	tINLCR   = 0x40
	tIXON    = 0x400
	tIUTF8   = 0x4000
	tOPOST   = 0x1
	tONLCR   = 0x4
	tISIG    = 0x1
	tICANON  = 0x2
	tECHO    = 0x8
	tECHOE   = 0x10
	tECHOK   = 0x20
	tECHONL  = 0x40
	tECHOCTL = 0x200
	tTOSTOP  = 0x100
	tECHOKE  = 0x800
	tIEXTEN  = 0x8000

	vINTR   = 0
	vQUIT   = 1
	vERASE  = 2
	vKILL   = 3
	vEOF    = 4
	vTIME   = 5
	vMIN    = 6
	vSUSP   = 10
	vWERASE = 14
)

// maxLine is the longest line canonical mode takes, without its newline.
const maxLine = 4095

type termios struct {
	iflag, oflag, cflag, lflag uint32
	line                       byte
	cc                         [19]byte
}

func defaultTermios() termios {
	t := termios{
		iflag: tICRNL | tIXON | tIUTF8,
		oflag: tOPOST | tONLCR,
		cflag: 0xbf,
		lflag: tISIG | tICANON | tECHO | tECHOE | tECHOK | tECHOCTL | tECHOKE | tIEXTEN,
	}
	copy(t.cc[:], []byte{3, 0x1c, 0x7f, 0x15, 4, 0, 1, 0, 0x11, 0x13, 0x1a, 0, 0x12, 0xf, 0x17, 0x16, 0})
	return t
}

func (t *termios) encode() []byte {
	b := make([]byte, 36)
	le := binary.LittleEndian
	le.PutUint32(b[0:], t.iflag)
	le.PutUint32(b[4:], t.oflag)
	le.PutUint32(b[8:], t.cflag)
	le.PutUint32(b[12:], t.lflag)
	b[16] = t.line
	copy(b[17:], t.cc[:])
	return b
}

func decodeTermios(b []byte) termios {
	le := binary.LittleEndian
	t := termios{iflag: le.Uint32(b[0:]), oflag: le.Uint32(b[4:]), cflag: le.Uint32(b[8:]), lflag: le.Uint32(b[12:]), line: b[16]}
	copy(t.cc[:], b[17:36])
	return t
}

// TTY is a terminal backed by a host stream (console or API attach) or, if pty
// is set, by a master side that the guest holds (pty.go).
type TTY struct {
	mu         sync.Mutex
	k          *Kernel
	out        io.Writer
	tio        termios
	cooked     []byte // ready for read()
	line       []byte // canonical line being edited
	eofs       []int  // offsets in cooked where ^D was typed
	hup        bool
	q          WaitQueue
	rows, cols uint16
	sid, fg    int

	index  int        // N of /dev/pts/N
	ino    *vfs.Inode // its node
	slaves int        // opens of the slave side
	owner  *Process   // of a host terminal: the process it was made for

	// Guest pseudo-terminals only.
	pty         bool
	locked      bool   // until TIOCSPTLCK the slave cannot be opened
	slaveClosed bool   // the last open of the slave side was closed
	outBuf      []byte // output the master has not read
}

// NewTTY creates a terminal reading from in and writing to out.
func NewTTY(in io.Reader, out io.Writer, rows, cols uint16) *TTY {
	if rows == 0 || cols == 0 {
		rows, cols = 24, 80
	}
	t := &TTY{out: out, tio: defaultTermios(), rows: rows, cols: cols}
	go t.pump(in)
	return t
}

func (t *TTY) setSession(sid, pgrp int) {
	t.mu.Lock()
	t.sid, t.fg = sid, pgrp
	t.mu.Unlock()
}

// Resize updates the window size and signals the foreground group.
func (t *TTY) Resize(rows, cols uint16) {
	t.mu.Lock()
	changed := t.rows != rows || t.cols != cols
	t.rows, t.cols = rows, cols
	t.mu.Unlock()
	if changed {
		t.signalFg(SIGWINCH)
	}
}

func (t *TTY) signalFg(sig int) {
	t.mu.Lock()
	k, fg := t.k, t.fg
	t.mu.Unlock()
	if k == nil || fg == 0 {
		return
	}
	k.mu.Lock()
	var ps []*Process
	for _, p := range k.procs {
		if p.PGID == fg {
			ps = append(ps, p)
		}
	}
	k.mu.Unlock()
	for _, p := range ps {
		p.signal(SigInfo{Signo: sig, Code: SI_KERNEL})
	}
}

func (t *TTY) pump(in io.Reader) {
	buf := make([]byte, 4096)
	for {
		n, err := in.Read(buf)
		if n > 0 {
			t.input(buf[:n])
		}
		if err != nil {
			t.mu.Lock()
			t.hup = true
			t.mu.Unlock()
			t.q.Notify()
			return
		}
	}
}

func (t *TTY) echo(b []byte) {
	if len(b) > 0 {
		t.emit(t.postProcess(b))
	}
}

func (t *TTY) postProcess(b []byte) []byte {
	if t.tio.oflag&tOPOST == 0 || t.tio.oflag&tONLCR == 0 {
		return b
	}
	out := make([]byte, 0, len(b)+8)
	for _, c := range b {
		if c == '\n' {
			out = append(out, '\r')
		}
		out = append(out, c)
	}
	return out
}

func (t *TTY) input(data []byte) {
	var sigs []int
	t.mu.Lock()
	tio := &t.tio
	for _, c := range data {
		if tio.iflag&tIGNCR != 0 && c == '\r' {
			continue
		}
		if tio.iflag&tICRNL != 0 && c == '\r' {
			c = '\n'
		} else if tio.iflag&tINLCR != 0 && c == '\n' {
			c = '\r'
		}
		if tio.lflag&tISIG != 0 {
			sig := 0
			switch c {
			case tio.cc[vINTR]:
				sig = SIGINT
			case tio.cc[vQUIT]:
				sig = SIGQUIT
			case tio.cc[vSUSP]:
				sig = SIGTSTP
			}
			if sig != 0 && c != 0 {
				sigs = append(sigs, sig)
				t.line = t.line[:0]
				if tio.lflag&tECHO != 0 {
					t.echo([]byte{'^', c + '@', '\n'})
				}
				continue
			}
		}
		if tio.lflag&tICANON == 0 {
			t.cooked = append(t.cooked, c)
			if tio.lflag&tECHO != 0 {
				t.echo([]byte{c})
			}
			continue
		}
		switch {
		case c == tio.cc[vERASE] || c == 0x08:
			if len(t.line) > 0 {
				// Erase one UTF-8 character.
				i := len(t.line) - 1
				for i > 0 && t.line[i]&0xC0 == 0x80 {
					i--
				}
				t.line = t.line[:i]
				if tio.lflag&tECHOE != 0 && tio.lflag&tECHO != 0 {
					t.echo([]byte("\b \b"))
				}
			}
		case c == tio.cc[vWERASE] && tio.lflag&tIEXTEN != 0:
			for len(t.line) > 0 && t.line[len(t.line)-1] == ' ' {
				t.line = t.line[:len(t.line)-1]
				t.echo([]byte("\b \b"))
			}
			for len(t.line) > 0 && t.line[len(t.line)-1] != ' ' {
				t.line = t.line[:len(t.line)-1]
				t.echo([]byte("\b \b"))
			}
		case c == tio.cc[vKILL]:
			if tio.lflag&tECHO != 0 {
				for range t.line {
					t.echo([]byte("\b \b"))
				}
			}
			t.line = t.line[:0]
		case c == tio.cc[vEOF]:
			t.cooked = append(t.cooked, t.line...)
			t.line = t.line[:0]
			t.eofs = append(t.eofs, len(t.cooked))
		case c == '\n':
			t.line = append(t.line, c)
			t.cooked = append(t.cooked, t.line...)
			t.line = t.line[:0]
			if tio.lflag&(tECHO|tECHONL) != 0 {
				t.echo([]byte{'\n'})
			}
		default:
			if len(t.line) >= maxLine {
				continue
			}
			t.line = append(t.line, c)
			if tio.lflag&tECHO != 0 {
				if c < 0x20 && c != '\t' && tio.lflag&tECHOCTL != 0 {
					t.echo([]byte{'^', c + '@'})
				} else {
					t.echo([]byte{c})
				}
			}
		}
	}
	t.mu.Unlock()
	t.q.Notify()
	for _, s := range sigs {
		t.signalFg(s)
	}
}

type ttyFile struct {
	fileBase
	tty *TTY
}

func (f *ttyFile) Queue() *WaitQueue { return &f.tty.q }

func (f *ttyFile) Readiness(mask uint32) uint32 {
	t := f.tty
	t.mu.Lock()
	defer t.mu.Unlock()
	var r uint32
	if len(t.outBuf) < ptyBuf {
		r |= POLLOUT | POLLWRNORM
	}
	if len(t.cooked) > 0 || len(t.eofs) > 0 {
		r |= POLLIN | POLLRDNORM
	}
	if t.hup {
		r |= POLLHUP | POLLIN
	}
	return r & (mask | POLLHUP)
}

func (f *ttyFile) Read(th *Thread, file *File, p []byte) (int, error) {
	t := f.tty
	if err := t.backgroundAccess(th, SIGTTIN); err != nil {
		return 0, err
	}
	ch := make(chan struct{}, 1)
	t.q.Subscribe(ch)
	defer t.q.Unsubscribe(ch)
	for {
		t.mu.Lock()
		if len(t.eofs) > 0 && t.eofs[0] == 0 {
			t.eofs = t.eofs[1:]
			t.mu.Unlock()
			return 0, nil
		}
		if len(t.cooked) > 0 {
			full := len(t.cooked) >= ptyBuf
			avail := t.cooked
			if len(t.eofs) > 0 {
				avail = avail[:t.eofs[0]]
			}
			n := copy(p, avail)
			if t.tio.lflag&tICANON != 0 {
				// Canonical reads return at most one line.
				if i := indexByte(t.cooked[:n], '\n'); i >= 0 {
					n = i + 1
				}
			}
			if len(t.eofs) > 0 && t.eofs[0] == n && n > 0 && t.cooked[n-1] != '\n' {
				t.eofs = t.eofs[1:] // the ^D only ended this line early
			}
			for i := range t.eofs {
				t.eofs[i] -= n
			}
			t.cooked = t.cooked[n:]
			t.mu.Unlock()
			if full {
				t.q.Notify()
			}
			return n, nil
		}
		if t.hup {
			t.mu.Unlock()
			return 0, nil
		}
		if t.tio.lflag&tICANON == 0 && t.tio.cc[vMIN] == 0 && t.tio.cc[vTIME] == 0 {
			t.mu.Unlock()
			return 0, nil
		}
		t.mu.Unlock()
		if file.NonBlock() {
			return 0, EAGAIN
		}
		if err := th.Block(ch, -1); err == EINTR {
			return 0, ERESTARTSYS
		}
	}
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

func (f *ttyFile) Write(th *Thread, file *File, p []byte) (int, error) {
	t := f.tty
	t.mu.Lock()
	tostop := t.tio.lflag&tTOSTOP != 0
	t.mu.Unlock()
	if tostop {
		if err := t.backgroundAccess(th, SIGTTOU); err != nil {
			return 0, err
		}
	}
	if t.pty {
		return t.writePty(th, file, p)
	}
	t.mu.Lock()
	out := t.postProcess(p)
	t.mu.Unlock()
	if _, err := t.out.Write(out); err != nil {
		return 0, EIO
	}
	return len(p), nil
}

func (f *ttyFile) Stat(*File) (Stat, error) {
	return inodeStat(f.tty.ino), nil
}

const (
	TCGETS      = 0x5401
	TCSETS      = 0x5402
	TCSETSW     = 0x5403
	TCSETSF     = 0x5404
	TCSBRK      = 0x5409
	TCXONC      = 0x540A
	TCFLSH      = 0x540B
	TIOCSCTTY   = 0x540E
	TIOCGPGRP   = 0x540F
	TIOCSPGRP   = 0x5410
	TIOCOUTQ    = 0x5411
	TIOCGWINSZ  = 0x5413
	TIOCSWINSZ  = 0x5414
	FIONREAD    = 0x541B
	TIOCNOTTY   = 0x5422
	TIOCGSID    = 0x5429
	TIOCGPTN    = 0x80045430
	TIOCSPTLCK  = 0x40045431
	TIOCGPTPEER = 0x5441
)

func (f *ttyFile) Ioctl(th *Thread, file *File, cmd, arg uint64) (uint64, error) {
	t := f.tty
	mm := th.P.MM
	switch cmd {
	case TCGETS:
		t.mu.Lock()
		b := t.tio.encode()
		t.mu.Unlock()
		return 0, mm.CopyOut(arg, b)
	case TCSETS, TCSETSW, TCSETSF:
		b := make([]byte, 36)
		if err := mm.CopyIn(arg, b); err != nil {
			return 0, EFAULT
		}
		t.mu.Lock()
		old := t.tio.lflag
		t.tio = decodeTermios(b)
		if cmd == TCSETSF {
			t.cooked, t.line, t.eofs = nil, nil, nil
		}
		if old&tICANON != 0 && t.tio.lflag&tICANON == 0 {
			// Switching to raw: make the pending line readable.
			t.cooked = append(t.cooked, t.line...)
			t.line, t.eofs = nil, nil
		}
		t.mu.Unlock()
		t.q.Notify()
		return 0, nil
	case TIOCGWINSZ:
		t.mu.Lock()
		b := make([]byte, 8)
		binary.LittleEndian.PutUint16(b[0:], t.rows)
		binary.LittleEndian.PutUint16(b[2:], t.cols)
		t.mu.Unlock()
		return 0, mm.CopyOut(arg, b)
	case TIOCSWINSZ:
		b := make([]byte, 8)
		if err := mm.CopyIn(arg, b); err != nil {
			return 0, EFAULT
		}
		t.Resize(binary.LittleEndian.Uint16(b[0:]), binary.LittleEndian.Uint16(b[2:]))
		return 0, nil
	case TIOCGPGRP:
		if err := t.checkCtty(th.P); err != nil {
			return 0, err
		}
		t.mu.Lock()
		fg := t.fg
		t.mu.Unlock()
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(fg))
		return 0, mm.CopyOut(arg, b[:])
	case TIOCSPGRP:
		if err := t.checkCtty(th.P); err != nil {
			return 0, err
		}
		var b [4]byte
		if err := mm.CopyIn(arg, b[:]); err != nil {
			return 0, EFAULT
		}
		t.mu.Lock()
		t.fg = int(int32(binary.LittleEndian.Uint32(b[:])))
		t.mu.Unlock()
		return 0, nil
	case TIOCGSID:
		t.mu.Lock()
		sid := t.sid
		t.mu.Unlock()
		if sid == 0 {
			return 0, ENOTTY
		}
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(sid))
		return 0, mm.CopyOut(arg, b[:])
	case TIOCSCTTY:
		return 0, t.acquire(th.P)
	case TIOCNOTTY:
		if err := t.checkCtty(th.P); err != nil {
			return 0, err
		}
		th.P.leaveTTY(false)
		return 0, nil
	case FIONREAD:
		t.mu.Lock()
		n := len(t.cooked)
		t.mu.Unlock()
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(n))
		return 0, mm.CopyOut(arg, b[:])
	case TIOCOUTQ:
		return 0, mm.CopyOut(arg, make([]byte, 4))
	case TCSBRK, TCXONC:
		return 0, nil
	case TCFLSH:
		return 0, t.flush(arg)
	}
	return 0, ENOTTY
}

// NewTTYFile opens the terminal as a file, for the stdio of a process that
// Spawn starts as user uid with this TTY. The terminal leaves /dev/pts when
// that process exits.
func (k *Kernel) NewTTYFile(t *TTY, uid uint32) (*File, error) {
	if err := k.ptys.add(t, uid); err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.k = k
	t.slaves++
	t.mu.Unlock()
	return NewFile(devFile{&ttyFile{tty: t}, t.ino}, t.ino, O_RDWR, "/dev/pts/"+strconv.Itoa(t.index)), nil
}

// ---- non-terminal host stdio ----

type hostInput struct {
	fileBase
	mu  sync.Mutex
	buf []byte
	eof bool
	q   WaitQueue
}

// NewHostInput makes a readable file fed from r (non-tty stdin).
func NewHostInput(r io.Reader) *File {
	h := &hostInput{}
	h.feed(r)
	return NewFile(h, nil, O_RDONLY, "pipe:[stdin]")
}

// feed copies r into the buffer in the background.
func (h *hostInput) feed(r io.Reader) {
	go func() {
		b := make([]byte, 32<<10)
		for {
			n, err := r.Read(b)
			h.mu.Lock()
			h.buf = append(h.buf, b[:n]...)
			if err != nil {
				h.eof = true
			}
			h.mu.Unlock()
			h.q.Notify()
			if err != nil {
				return
			}
			// Back-pressure: don't buffer unboundedly.
			for {
				h.mu.Lock()
				full := len(h.buf) > 1<<20
				h.mu.Unlock()
				if !full {
					break
				}
				ch := make(chan struct{}, 1)
				h.q.Subscribe(ch)
				<-ch
				h.q.Unsubscribe(ch)
			}
		}
	}()
}

func (h *hostInput) Queue() *WaitQueue { return &h.q }

func (h *hostInput) Readiness(mask uint32) uint32 {
	h.mu.Lock()
	defer h.mu.Unlock()
	var r uint32
	if len(h.buf) > 0 || h.eof {
		r |= POLLIN
	}
	if h.eof && len(h.buf) == 0 {
		r |= POLLHUP
	}
	return r & (mask | POLLHUP)
}

func (h *hostInput) Read(t *Thread, f *File, p []byte) (int, error) {
	ch := make(chan struct{}, 1)
	h.q.Subscribe(ch)
	defer h.q.Unsubscribe(ch)
	for {
		h.mu.Lock()
		if len(h.buf) > 0 {
			n := copy(p, h.buf)
			h.buf = h.buf[n:]
			h.mu.Unlock()
			h.q.Notify()
			return n, nil
		}
		if h.eof {
			h.mu.Unlock()
			return 0, nil
		}
		h.mu.Unlock()
		if f.NonBlock() {
			return 0, EAGAIN
		}
		if err := t.Block(ch, -1); err == EINTR {
			return 0, ERESTARTSYS
		}
	}
}

type hostOutput struct {
	fileBase
	mu sync.Mutex
	w  io.Writer
}

// NewHostOutput makes a writable file that forwards to w.
func NewHostOutput(w io.Writer) *File {
	return NewFile(&hostOutput{w: w}, nil, O_WRONLY, "pipe:[stdout]")
}

func (h *hostOutput) Write(t *Thread, f *File, p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	n, err := h.w.Write(p)
	if err != nil {
		return n, EPIPE
	}
	return n, nil
}

func (h *hostOutput) Readiness(mask uint32) uint32 { return POLLOUT & mask }
