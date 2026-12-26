package kernel

// bacon's input method in Android (bacon-contrib's ime-android, BaconIme)
// connects to /dev/bacon_ime: the text of the input methods of the computer
// that shows the device (composed text, emoji, dictation), and the two
// clipboards. The kernel only passes messages between it and the screen's
// viewers, as they are: a u32 length (little-endian) of what follows, a type
// byte and the type's payload. The viewers send the types 1 to 99 (text,
// the computer's clipboard), the input method 100 and up (where the editor
// is, which kind it is, the device's clipboard); see BaconIme.java.

import (
	"encoding/binary"
	"io"
	"net"
	"sync"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

const (
	imeSocket     = "bacon_ime" // in /dev
	imeMaxMessage = 1 << 20     // as BaconIme takes
)

// imeBridge is the connection to the input method, the latest one.
type imeBridge struct {
	toViewers func([]byte) // the screen's IME
	mu        sync.Mutex
	conn      net.Conn
}

// setupIME makes /dev/bacon_ime, for Android with a screen.
func (k *Kernel) setupIME(dev *vfs.Inode) {
	if k.Screen == nil {
		return
	}
	b := &imeBridge{toViewers: k.Screen.IME}
	n, err := dev.Create(imeSocket, S_IFSOCK|0o666, 0, 0) // apps connect: the input method is one
	if err != nil {
		return
	}
	s := &socket{
		k: k, family: AF_UNIX, typ: SOCK_STREAM, state: ssListening, hostServe: b.serve,
		local: sockAddr{family: AF_UNIX, path: "/dev/" + imeSocket}, opts: map[[2]int][]byte{},
	}
	n.Socket = s
	k.served.Store(n, s)
	k.Screen.OnIME = b.toIME
}

// serve reads the input method's messages and gives them to the viewers.
func (b *imeBridge) serve(c net.Conn) {
	b.mu.Lock()
	if b.conn != nil {
		b.conn.Close() // an input method that started again
	}
	b.conn = c
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		if b.conn == c {
			b.conn = nil
		}
		b.mu.Unlock()
		c.Close()
	}()
	for {
		m, err := readIMEMessage(c)
		if err != nil {
			return
		}
		b.toViewers(m)
	}
}

// toIME gives a viewer's message to the input method, if it is there.
func (b *imeBridge) toIME(m []byte) {
	if len(m) == 0 || len(m) > imeMaxMessage {
		return
	}
	b.mu.Lock()
	c := b.conn
	b.mu.Unlock()
	if c == nil {
		return
	}
	buf := binary.LittleEndian.AppendUint32(make([]byte, 0, 4+len(m)), uint32(len(m)))
	c.Write(append(buf, m...))
}

// readIMEMessage reads a message: its type and payload, without the length.
func readIMEMessage(r io.Reader) ([]byte, error) {
	var h [4]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(h[:])
	if n == 0 || n > imeMaxMessage {
		return nil, io.ErrUnexpectedEOF
	}
	m := make([]byte, n)
	if _, err := io.ReadFull(r, m); err != nil {
		return nil, err
	}
	return m, nil
}
