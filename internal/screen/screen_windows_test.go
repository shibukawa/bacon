package screen

import (
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// protection is the protection of the page at addr (PAGE_*).
func protection(addr uintptr) uint32 {
	var mi windows.MemoryBasicInformation
	if windows.VirtualQuery(addr, &mi, unsafe.Sizeof(mi)) != nil {
		return 0
	}
	return mi.Protect
}

func pixels(addr uintptr, n int) []uint32 {
	return unsafe.Slice((*uint32)(*(*unsafe.Pointer)(unsafe.Pointer(&addr))), n)
}

// TestViewer shows two frames to a viewer in another process (this test
// binary again), which checks their pixels in its views of the sections,
// sends a touch back, and is told when a buffer goes.
func TestViewer(t *testing.T) {
	name := fmt.Sprintf("com.github.shibukawa.bacon.screen.test.%d", os.Getpid())
	s := NewServer(Mode{Width: 64, Height: 32, DPI: 160, Refresh: 60})
	got := make(chan Event, 4)
	s.OnInput = func(e Event) { got <- e }
	if err := s.Listen(name); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var bufs [2]*Buffer
	for i := range bufs {
		b, err := NewBuffer(64, 32, 256, 256*32)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Free()
		px := pixels(b.Host, int(b.Size/4))
		for j := range px {
			px[j] = 0xff000000 | uint32(i+1)*0x111111
		}
		bufs[i] = b
	}
	s.Show(&Frame{Buffer: bufs[0], Format: XRGB8888, Width: 64, Height: 32, Pitch: 256})

	cmd := exec.Command(os.Args[0], "-test.run=^TestViewerHelper$")
	cmd.Env = append(os.Environ(), "BACON_SCREEN_TEST="+name)
	out := make(chan string, 1)
	go func() {
		b, err := cmd.CombinedOutput()
		out <- fmt.Sprintf("%s %v", b, err)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for s.Viewers() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("no viewer: %s", <-out)
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-s.Show(&Frame{Buffer: bufs[1], Format: XRGB8888, Width: 64, Height: 32, Pitch: 256}):
	case <-time.After(5 * time.Second):
		t.Fatal("second frame not shown")
	}
	select {
	case e := <-got:
		if e.Kind != TouchDown || e.X != 3 || e.Y != 4 {
			t.Fatalf("input %+v", e)
		}
	case o := <-out:
		t.Fatalf("viewer: %s", o)
	case <-time.After(10 * time.Second):
		t.Fatal("no input")
	}
	s.Forget(bufs[0])
	time.Sleep(100 * time.Millisecond)
	s.Close()
	if o := <-out; o != "ok\nPASS\n <nil>" {
		t.Fatalf("viewer: %q", o)
	}
}

// TestViewerHelper is the viewer of TestViewer.
func TestViewerHelper(t *testing.T) {
	name := os.Getenv("BACON_SCREEN_TEST")
	if name == "" {
		t.Skip("run by TestViewer")
	}
	c, err := Dial(name)
	if err != nil {
		t.Fatal(err)
	}
	if c.Mode.Width != 64 || c.Mode.Height != 32 {
		t.Fatalf("mode %+v", c.Mode)
	}
	surfaces := map[uint32]uintptr{}
	shown, forgot := 0, 0
	for {
		switch m := c.Next().(type) {
		case Added:
			surfaces[m.ID] = m.Surface
		case Show:
			base, size := Memory(surfaces[m.ID])
			if base == 0 || size < 256*32 {
				t.Fatalf("buffer %d: %#x %d", m.ID, base, size)
			}
			shown++
			want := 0xff000000 | uint32(shown)*0x111111
			if px := pixels(base, 256*32/4)[(256*31+4*63)/4]; px != want {
				t.Fatalf("frame %d: pixel %#x, not %#x", shown, px, want)
			}
			c.Shown(m.Seq)
			if shown == 2 {
				c.Input(Event{Kind: TouchDown, X: 3, Y: 4})
			}
		case Forget:
			Release(surfaces[m.ID])
			delete(surfaces, m.ID)
			forgot++
		case Closed:
			if shown != 2 || forgot != 1 {
				t.Fatalf("%d frames, %d buffers forgotten", shown, forgot)
			}
			for _, s := range surfaces {
				Release(s)
			}
			fmt.Println("ok")
			return
		}
	}
}

// TestNoScreen: a screen that is not there is ErrNoScreen.
func TestNoScreen(t *testing.T) {
	if _, err := Dial(fmt.Sprintf("com.github.shibukawa.bacon.screen.none.%d", os.Getpid())); err != ErrNoScreen {
		t.Fatalf("Dial: %v", err)
	}
}

// TestViewerReadOnly: a viewer's view of a buffer cannot be written.
func TestViewerReadOnly(t *testing.T) {
	name := fmt.Sprintf("com.github.shibukawa.bacon.screen.ro.%d", os.Getpid())
	s := NewServer(Mode{Width: 64, Height: 32, DPI: 160, Refresh: 60})
	if err := s.Listen(name); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	b, err := NewBuffer(64, 32, 256, 256*32)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Free()
	s.Show(&Frame{Buffer: b, Format: XRGB8888, Width: 64, Height: 32, Pitch: 256})
	c, err := Dial(name)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	a, ok := c.Next().(Added)
	if !ok {
		t.Fatal("no buffer")
	}
	defer Release(a.Surface)
	base, size := Memory(a.Surface)
	if base == 0 || size < 256*32 {
		t.Fatalf("memory %#x %d", base, size)
	}
	if p := protection(base); p != 0x02 { // PAGE_READONLY
		t.Fatalf("protection %#x", p)
	}
}
