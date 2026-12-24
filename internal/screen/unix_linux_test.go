package screen

import (
	"fmt"
	"os"
	"testing"
	"time"
	"unsafe"
)

// TestSocket shows two frames to a viewer, which reads their pixels from
// the buffers it got and says that it showed them; a touch and a rotation
// go back; the viewer hears that the screen goes when it is closed.
func TestSocket(t *testing.T) {
	name := fmt.Sprintf("com.github.shibukawa.bacon.screen.test.%d", os.Getpid())
	s := NewServer(Mode{Width: 64, Height: 32, DPI: 160, Refresh: 60})
	got := make(chan Event, 4)
	s.OnInput = func(e Event) { got <- e }
	if err := s.Listen(name); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := Dial(name + ".none"); err != ErrNoScreen {
		t.Fatalf("dial of nothing: %v", err)
	}
	var bufs [2]*Buffer
	for i := range bufs {
		b, err := NewBuffer(64, 32, 256, 256*32)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Free()
		px := unsafe.Slice((*uint32)(ptrOf(b.Host)), b.Size/4)
		for j := range px {
			px[j] = 0xff000000 | uint32(i+1)*0x111111
		}
		bufs[i] = b
	}
	s.Show(&Frame{Buffer: bufs[0], Format: XRGB8888, Width: 64, Height: 32, Pitch: 256})

	c, err := Dial(name)
	if err != nil {
		t.Fatal(err)
	}
	if c.Mode.Width != 64 || c.Mode.Height != 32 || c.Rotation != 0 {
		t.Fatalf("mode %+v, rotation %d", c.Mode, c.Rotation)
	}
	msgs := make(chan any, 16)
	go func() {
		for {
			m := c.Next()
			msgs <- m
			if _, ok := m.(Closed); ok {
				return
			}
		}
	}()
	next := func() any {
		select {
		case m := <-msgs:
			return m
		case <-time.After(5 * time.Second):
			t.Fatal("nothing from the screen")
		}
		return nil
	}
	surfaces := map[uint32]uintptr{}
	pixel := func(sh Show) uint32 {
		base, size := Memory(surfaces[sh.ID])
		if base == 0 || size < 256*32 {
			t.Fatalf("buffer %d: %#x, %d bytes", sh.ID, base, size)
		}
		return *(*uint32)(ptrOf(base + 256*5 + 4*7))
	}
	shown := 0
	for shown < 2 {
		switch m := next().(type) {
		case Added:
			surfaces[m.ID] = m.Surface
		case Show:
			if want := 0xff000000 | uint32(shown+1)*0x111111; pixel(m) != want {
				t.Fatalf("frame %d: pixel %#x, want %#x", m.Seq, pixel(m), want)
			}
			if err := c.Shown(m.Seq); err != nil {
				t.Fatal(err)
			}
			if shown++; shown == 1 {
				// The flip completes when the viewer said so.
				go func() {
					select {
					case <-s.Show(&Frame{Buffer: bufs[1], Format: XRGB8888, Width: 64, Height: 32, Pitch: 256}):
					case <-time.After(ackTimeout / 2):
						t.Error("flip waited for the timeout")
					}
				}()
			}
		default:
			t.Fatalf("message %#v", m)
		}
	}
	if s.Viewers() != 1 {
		t.Fatalf("%d viewers", s.Viewers())
	}
	if err := c.Input(Event{Kind: TouchDown, X: 3, Y: 4}); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-got:
		if e.Kind != TouchDown || e.X != 3 || e.Y != 4 {
			t.Fatalf("input %+v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no input")
	}
	c.Rotate(Rotation90)
	if m, ok := next().(Rotated); !ok || m.Rotation != Rotation90 || s.Rotation() != Rotation90 {
		t.Fatalf("rotation: %#v, screen's %d", m, s.Rotation())
	}
	s.Forget(bufs[0])
	if m, ok := next().(Forget); !ok || surfaces[m.ID] == 0 {
		t.Fatalf("forget: %#v", m)
	} else {
		Release(surfaces[m.ID])
	}
	s.Close()
	if _, ok := next().(Closed); !ok {
		t.Fatal("not closed")
	}
	c.Close()
	if _, err := Dial(name); err != ErrNoScreen {
		t.Fatalf("dial after close: %v", err)
	}
}

// TestClientClose: a viewer that goes is no longer waited for, and a Next
// that waits returns.
func TestClientClose(t *testing.T) {
	name := fmt.Sprintf("com.github.shibukawa.bacon.screen.close.%d", os.Getpid())
	s := NewServer(Mode{Width: 64, Height: 32, DPI: 160, Refresh: 60})
	if err := s.Listen(name); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, err := Dial(name)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); s.Viewers() != 1; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no viewer")
		}
	}
	ended := make(chan any, 1)
	go func() { ended <- c.Next() }()
	time.Sleep(20 * time.Millisecond)
	c.Close()
	select {
	case m := <-ended:
		if _, ok := m.(Closed); !ok {
			t.Fatalf("next: %#v", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Next still waits")
	}
	for deadline := time.Now().Add(5 * time.Second); s.Viewers() != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the viewer stays")
		}
	}
}

// TestCloseUnread: a client that never reads (bacon android key) while
// frames come closes after its last key's release, which still arrives:
// a socket closed with messages unread resets the other side.
func TestCloseUnread(t *testing.T) {
	name := fmt.Sprintf("com.github.shibukawa.bacon.screen.unread.%d", os.Getpid())
	s := NewServer(Mode{Width: 64, Height: 32, DPI: 160, Refresh: 60})
	got := make(chan Event, 8)
	s.OnInput = func(e Event) { got <- e }
	if err := s.Listen(name); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	b, err := NewBuffer(64, 32, 256, 256*32)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Free()
	c, err := Dial(name)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); s.Viewers() != 1; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no viewer")
		}
	}
	for range 20 { // more than the socket queues
		s.Show(&Frame{Buffer: b, Format: XRGB8888, Width: 64, Height: 32, Pitch: 256})
	}
	c.Input(Event{Kind: KeyDown, Code: KeyHome})
	c.Input(Event{Kind: KeyUp, Code: KeyHome})
	c.Close()
	for _, want := range []uint8{KeyDown, KeyUp} {
		select {
		case e := <-got:
			if e.Kind != want {
				t.Fatalf("event %+v, want kind %d", e, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no event of kind %d", want)
		}
	}
}
