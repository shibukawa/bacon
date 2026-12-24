//go:build darwin && arm64

package screen

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// TestViewer shows two frames to a viewer in another process (this test
// binary again), which checks their pixels and sends a touch back.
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
		px := unsafe.Slice((*uint32)(ptrOf(b.Host)), b.Size/4)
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
	shown := 0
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
			if px := *(*uint32)(unsafe.Add(*(*unsafe.Pointer)(unsafe.Pointer(&base)), 256*31+4*63)); px != want {
				t.Fatalf("frame %d: pixel %#x, not %#x", shown, px, want)
			}
			c.Shown(m.Seq)
			if shown == 2 {
				c.Input(Event{Kind: TouchDown, X: 3, Y: 4})
			}
		case Closed:
			if shown != 2 {
				t.Fatalf("%d frames", shown)
			}
			for _, s := range surfaces {
				Release(s)
			}
			fmt.Println("ok")
			return
		}
	}
}

func TestShmBufferPublish(t *testing.T) {
	b, err := NewShmBuffer(64, 32, 256, 256*32)
	if err != nil {
		t.Skip(err) // no IOSurface here
	}
	defer b.Free()
	if b.File == nil || b.shadow == 0 || b.Host == b.shadow {
		t.Fatalf("not a shm buffer: %+v", b)
	}
	mem := bytesAt(b.Host, int(b.Size))
	shown := bytesAt(b.shadow, int(b.Size))
	for i := range mem {
		mem[i] = byte(i * 7)
	}
	if shown[7] == mem[7] {
		t.Fatal("the IOSurface has the frame before it was published")
	}
	b.publish()
	for _, i := range []int{0, 7, 255, 256*32 - 1} {
		if shown[i] != mem[i] {
			t.Fatalf("byte %d: shown %d, drawn %d", i, shown[i], mem[i])
		}
	}
	// The shm is the memory: what a mapping of File sees.
	m, err := syscall.Mmap(int(b.File.Fd()), 0, int(b.Size), syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Munmap(m)
	if m[255] != mem[255] {
		t.Fatalf("the file has %d, the buffer %d", m[255], mem[255])
	}
}
