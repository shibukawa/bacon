package container

import (
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/shibukawa/bacon/internal/screen"
)

// TestKMS runs testdata/kms on a small screen: it shows red, green and blue
// frames, which the screen sees, and reads a touch and a key that this test
// sends once the blue one is up.
func TestKMS(t *testing.T) {
	g := guestImage(t, "kms")
	var (
		mu     sync.Mutex
		colors []uint32
		c      *Container
		sent   bool
	)
	var out syncBuf
	mode := screen.Mode{Width: 320, Height: 240, DPI: 160, Refresh: 60}
	spec := Spec{Image: g.im, Cmd: []string{"/kms"}, RAM: 256 << 20, MemFS: true, Stdout: &out, Stderr: &out, Screen: &mode}
	spec.OnFrame = func(f *screen.Frame) {
		if f == nil || f.Buffer == nil {
			return
		}
		if f.Width != 320 || f.Height != 240 || f.Format != screen.XRGB8888 {
			t.Errorf("frame %+v", f)
		}
		// The last pixel of the frame.
		off := uintptr(f.Offset) + uintptr(f.Pitch)*uintptr(f.Height-1) + 4*uintptr(f.Width-1)
		px := *(*uint32)(unsafe.Add(*(*unsafe.Pointer)(unsafe.Pointer(&f.Buffer.Host)), off)) & 0xffffff
		mu.Lock()
		defer mu.Unlock()
		if len(colors) == 0 || colors[len(colors)-1] != px {
			colors = append(colors, px)
		}
		if px == 0x0000ff && !sent {
			sent = true
			k := c.K
			go func() {
				time.Sleep(50 * time.Millisecond)
				k.Screen.OnInput(screen.Event{Kind: screen.TouchDown, X: 10, Y: 20})
				k.Screen.OnInput(screen.Event{Kind: screen.KeyDown, Code: 30}) // KEY_A
			}()
		}
	}
	var err error
	c, err = Create(g.store, testID(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Remove()
	defer c.Close()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if !c.M.Mem.HasWindows() {
		t.Skip("dumb buffers need host windows: not with stub processes")
	}
	done := make(chan int, 1)
	go func() { done <- c.Wait() }()
	select {
	case code := <-done:
		if code != 0 || out.String() != "ok\n" {
			t.Fatalf("exit %d, output %q", code, out.String())
		}
	case <-time.After(guestLimit):
		t.Fatalf("still running, output %q", out.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []uint32{0xff0000, 0x00ff00, 0x0000ff}; len(colors) != 3 || colors[0] != want[0] || colors[1] != want[1] || colors[2] != want[2] {
		t.Fatalf("frames %06x, not %06x", colors, want)
	}
}
