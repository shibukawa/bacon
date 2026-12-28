//go:build darwin && arm64

package screen

import (
	"errors"
	"fmt"

	"github.com/shibukawa/bacon/internal/mach"
)

// The protocol over Mach messages. The screen checks in a service; a viewer
// looks it up and sends msgHello with its own port. The screen answers with
// msgMode and a port of the viewer's own, where the viewer sends from then on.

const maxMsg = 64 << 10

func deallocPort(p uint32) { mach.Deallocate(p) }

// Listen makes the screen findable by viewers under name (ServiceName).
func (s *Server) Listen(name string) error {
	svc, err := mach.CheckIn(name)
	if err != nil {
		return fmt.Errorf("screen: check in %s: %w", name, err)
	}
	done := make(chan struct{})
	s.mu.Lock()
	s.stop = func() {
		close(done)
		mach.ReleaseReceive(svc) // ends the loop below
	}
	s.mu.Unlock()
	go func() {
		for {
			m, err := mach.ReceiveMsg(svc, maxMsg, -1)
			if err != nil {
				select {
				case <-done:
					return
				default:
				}
				continue
			}
			for _, p := range m.Ports {
				mach.Deallocate(p)
			}
			if m.ID != msgHello || m.Reply == 0 {
				if m.Reply != 0 {
					mach.Deallocate(m.Reply)
				}
				continue
			}
			s.serveViewer(m.Reply, done)
		}
	}()
	return nil
}

// serveViewer answers a hello from the viewer at port to.
func (s *Server) serveViewer(to mach.Port, done chan struct{}) {
	from, err := mach.NewReceivePort() // with a send right, which goes to the viewer
	if err != nil {
		mach.Deallocate(to)
		return
	}
	if err := mach.SendMsg(to, &mach.Msg{ID: msgMode, Data: s.modeData(), Ports: []mach.Port{from}}, 1000); err != nil {
		mach.Deallocate(to)
		mach.DestroyPort(from)
		return
	}
	mach.Deallocate(from) // the send right, now the viewer's
	v := &viewer{send: func(id int32, data []byte, b *Buffer) error {
		m := &mach.Msg{ID: id, Data: data}
		if b != nil {
			if b.surf == 0 {
				return errors.New("screen: buffer freed")
			}
			m.Ports = []mach.Port{b.machPort()}
		}
		// A viewer that does not read for this long is left behind.
		return mach.SendMsg(to, m, 200)
	}}
	if !s.addViewer(v) {
		mach.Deallocate(to)
		mach.ReleaseReceive(from)
		return
	}
	go func() {
		defer func() {
			s.removeViewer(v)
			mach.Deallocate(to)
			mach.ReleaseReceive(from)
		}()
		for {
			m, err := mach.ReceiveMsg(from, maxMsg, 1000)
			select {
			case <-done:
				return
			default:
			}
			if err == mach.ErrTimedOut {
				s.mu.Lock()
				gone := v.closed
				s.mu.Unlock()
				if gone || mach.Dead(to) {
					return
				}
				continue
			}
			if err != nil {
				return
			}
			for _, p := range m.Ports {
				mach.Deallocate(p)
			}
			if m.Reply != 0 {
				mach.Deallocate(m.Reply)
			}
			s.received(v, m.ID, m.Data)
			if m.ID == msgBye {
				return
			}
		}
	}()
}

// Client is a viewer's connection to a screen.
type Client struct {
	Mode     Mode
	Rotation int       // how the device was turned when it connected (Rotated tells changes)
	Location Location  // where the device was when it connected (Located tells changes)
	in       mach.Port // ours
	out      mach.Port // the screen's port for us
}

// Dial connects to the screen of name.
func Dial(name string) (*Client, error) {
	svc, err := mach.LookUp(name)
	if err != nil {
		return nil, ErrNoScreen // BOOTSTRAP_UNKNOWN_SERVICE, mostly
	}
	defer mach.Deallocate(svc)
	in, err := mach.NewPort()
	if err != nil {
		return nil, err
	}
	var hello [4]byte
	le.PutUint32(hello[:], protocolVersion)
	if err := mach.SendMsg(svc, &mach.Msg{ID: msgHello, Data: hello[:], Reply: in}, 2000); err != nil {
		mach.ReleaseReceive(in)
		return nil, fmt.Errorf("screen %s: %w", name, err)
	}
	m, err := mach.ReceiveMsg(in, maxMsg, 5000)
	if err != nil {
		mach.ReleaseReceive(in)
		return nil, fmt.Errorf("screen %s: %w", name, err)
	}
	mode, ok := getMode(m.Data)
	if m.ID != msgMode || !ok || len(m.Ports) != 1 {
		mach.ReleaseReceive(in)
		return nil, fmt.Errorf("screen %s: bad answer %d", name, m.ID)
	}
	c := &Client{Mode: mode, in: in, out: m.Ports[0]}
	if len(m.Data) >= 20 {
		c.Rotation = int(le.Uint32(m.Data[16:])) & 3
	}
	if l, ok := getLocation(m.Data[min(len(m.Data), 20):]); ok {
		c.Location = l
	}
	return c, nil
}

// Next waits for what the screen sends: Added, Show, Forget, or Closed
// at the end.
func (c *Client) Next() any {
	for {
		m, err := mach.ReceiveMsg(c.in, maxMsg, 1000)
		if err == mach.ErrTimedOut {
			if mach.Dead(c.out) {
				return Closed{}
			}
			continue
		}
		if err != nil {
			return Closed{}
		}
		if m.Reply != 0 {
			mach.Deallocate(m.Reply)
		}
		switch m.ID {
		case msgBuffer:
			if len(m.Data) < 16 || len(m.Ports) != 1 {
				break
			}
			s := lookUpSurface(m.Ports[0])
			mach.Deallocate(m.Ports[0])
			if s == 0 {
				continue
			}
			return Added{ID: le.Uint32(m.Data), Width: le.Uint32(m.Data[4:]), Height: le.Uint32(m.Data[8:]), Pitch: le.Uint32(m.Data[12:]), Surface: s}
		case msgShow:
			if sh, ok := getShow(m.Data); ok {
				return sh
			}
		case msgFree:
			if len(m.Data) >= 4 {
				return Forget{ID: le.Uint32(m.Data)}
			}
		case msgRotate:
			if len(m.Data) >= 4 {
				return Rotated{Rotation: int(le.Uint32(m.Data)) & 3}
			}
		case msgLocation:
			if l, ok := getLocation(m.Data); ok {
				return Located{l}
			}
		case msgIME:
			if m, ok := getIME(m.Data); ok {
				return m
			}
		case msgBye:
			return Closed{}
		}
		for _, p := range m.Ports {
			mach.Deallocate(p)
		}
	}
}

// Shown says that the frame seq is on the window.
func (c *Client) Shown(seq uint64) error {
	var d [8]byte
	le.PutUint64(d[:], seq)
	return mach.SendMsg(c.out, &mach.Msg{ID: msgShown, Data: d[:]}, 1000)
}

// Rotate asks for the device to be turned so (Rotation0...): the screen
// tells every viewer (Rotated).
func (c *Client) Rotate(rotation int) error {
	return mach.SendMsg(c.out, &mach.Msg{ID: msgRotate, Data: le.AppendUint32(nil, uint32(rotation&3))}, 1000)
}

// SetLocation asks for the device to be at l, or where the host is
// (l.Host): the screen tells every viewer (Located).
func (c *Client) SetLocation(l Location) error {
	return mach.SendMsg(c.out, &mach.Msg{ID: msgLocation, Data: putLocation(nil, l)}, 1000)
}

// SendIME sends a message (its type, then its payload) to the input method
// in the device.
func (c *Client) SendIME(m []byte) error {
	return mach.SendMsg(c.out, &mach.Msg{ID: msgIME, Data: m}, 1000)
}

// Input sends input.
func (c *Client) Input(evs ...Event) error {
	return mach.SendMsg(c.out, &mach.Msg{ID: msgInput, Data: putEvents(evs)}, 1000)
}

// Close says goodbye.
func (c *Client) Close() {
	mach.SendMsg(c.out, &mach.Msg{ID: msgBye}, 100)
	mach.Deallocate(c.out)
	mach.ReleaseReceive(c.in)
}
