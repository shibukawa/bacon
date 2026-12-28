//go:build linux && (amd64 || arm64)

package screen

import (
	"fmt"
	"image"
	"math"
	"os"
	"slices"
	"testing"
	"time"
	"unsafe"
)

// TestView opens the viewer's window on a screen of quadrants: red, green,
// blue, white. It reads the window's pixels back from the X server and
// checks the colors, for an XRGB buffer and then an XBGR one, and turned
// left; it clicks into the middle, types "a", presses Home on the toolbar,
// scrolls and pinches, which come back here as input. The device's
// clipboard goes to X's and X's to the device; with
// BACON_TEST_IBUS_ENGINE (mozc-on, say, on an ibus-daemon of IBUS_ADDRESS)
// keys go to IBus and its text to the device's input method. It needs an X
// display with Vulkan (Xvfb and lavapipe will do), so it only runs with
// BACON_TEST_VIEWER=1.
func TestView(t *testing.T) {
	if os.Getenv("BACON_TEST_VIEWER") == "" {
		t.Skip("opens a window: set BACON_TEST_VIEWER=1")
	}
	const w, h = 200, 400
	name := fmt.Sprintf("com.github.shibukawa.bacon.screen.viewtest.%d", os.Getpid())
	s := NewServer(Mode{Width: w, Height: h, DPI: 160, Refresh: 60})
	s.Devices = func() []string { return []string{"GPU: none", "sound: speaker"} }
	input := make(chan Event, 256)
	s.OnInput = func(e Event) { input <- e }
	ime := make(chan []byte, 64)
	s.OnIME = func(m []byte) { ime <- m }
	if err := s.Listen(name); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	quadrants := func(rgba bool) *Buffer {
		b, err := NewBuffer(w, h, 4*w, 4*w*h)
		if err != nil {
			t.Fatal(err)
		}
		px := unsafe.Slice((*uint32)(ptrOf(b.Host)), w*h)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				r, g, bl := uint32(255), uint32(255), uint32(255)
				switch {
				case y < h/2 && x < w/2:
					g, bl = 0, 0
				case y < h/2:
					r, bl = 0, 0
				case x < w/2:
					r, g = 0, 0
				}
				if rgba {
					px[y*w+x] = bl<<16 | g<<8 | r // X is 0: the viewer must not care
				} else {
					px[y*w+x] = r<<16 | g<<8 | bl
				}
			}
		}
		return b
	}
	xrgb, xbgr := quadrants(false), quadrants(true)
	defer xrgb.Free()
	defer xbgr.Free()
	s.Show(&Frame{Buffer: xrgb, Format: XRGB8888, Width: w, Height: h, Pitch: 4 * w})

	views := make(chan *view, 1)
	testHook = func(v *view) { views <- v }
	defer func() { testHook = nil }()
	ended := make(chan error, 1)
	go func() { ended <- View(name, "bacon test", Options{}) }()
	var v *view
	select {
	case v = <-views:
	case err := <-ended:
		t.Fatalf("viewer: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("no window")
	}
	t.Logf("device %s, host memory import %v, XInput 2.%d, scale %v", v.r.name, v.r.hostImport, v.x.xiMinor, v.scale)
	// on runs f in the viewer's loop.
	on := func(f func()) {
		done := make(chan struct{})
		v.do(func() { f(); close(done) })
		select {
		case <-done:
		case err := <-ended:
			t.Fatalf("viewer ended: %v", err)
		case <-time.After(10 * time.Second):
			t.Fatal("the viewer's loop is stuck")
		}
	}
	// colors checks the quadrants as the window shows them, at points of
	// the screen's turned rectangle.
	colors := func(what string, want map[[2]float64][3]uint8) {
		t.Helper()
		var last string
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			var img []byte
			var lay layout
			on(func() {
				lay = v.lay
				img = v.x.windowImage(v.win, lay.w, lay.h)
			})
			if len(img) < 4*lay.w*lay.h {
				last = fmt.Sprintf("image of %d bytes", len(img))
				continue
			}
			ok := true
			last = ""
			for at, c := range want {
				x := lay.screen.Min.X + int(at[0]*float64(lay.screen.Dx()))
				y := lay.screen.Min.Y + int(at[1]*float64(lay.screen.Dy()))
				p := img[4*(y*lay.w+x):]
				got := [3]uint8{p[2], p[1], p[0]} // BGRX
				for i := range 3 {
					if math.Abs(float64(got[i])-float64(c[i])) > 8 {
						ok = false
					}
				}
				last += fmt.Sprintf(" %v: %v (want %v)", at, got, c)
			}
			if ok {
				return
			}
		}
		t.Fatalf("%s:%s", what, last)
	}
	red, green, blue, white := [3]uint8{255, 0, 0}, [3]uint8{0, 255, 0}, [3]uint8{0, 0, 255}, [3]uint8{255, 255, 255}
	upright := map[[2]float64][3]uint8{{0.25, 0.25}: red, {0.75, 0.25}: green, {0.25, 0.75}: blue, {0.75, 0.75}: white}
	colors("XRGB", upright)

	next := func(what string) Event {
		t.Helper()
		select {
		case e := <-input:
			return e
		case err := <-ended:
			t.Fatalf("viewer ended (%v) before %s", err, what)
		case <-time.After(10 * time.Second):
			t.Fatalf("no %s", what)
		}
		return Event{}
	}
	var mid image.Point
	on(func() { mid = v.lay.screen.Min.Add(v.lay.screen.Size().Div(2)) })
	on(func() { v.button(1, true, float64(mid.X), float64(mid.Y), 0) })
	if e := next("touch"); e.Kind != TouchDown || math.Abs(float64(e.X-w/2)) > 2 || math.Abs(float64(e.Y-h/2)) > 2 {
		t.Fatalf("touch %+v, not at %d,%d", e, w/2, h/2)
	}
	on(func() { v.button(1, false, float64(mid.X), float64(mid.Y), 0) })
	if e := next("end of touch"); e.Kind != TouchUp {
		t.Fatalf("not the end of the touch: %+v", e)
	}
	on(func() { v.key(38, true, 0); v.key(38, false, 0) }) // X's a
	if e := next("key"); e.Kind != KeyDown || e.Code != 30 {
		t.Fatalf("key %+v, not KEY_A", e)
	}
	if e := next("key up"); e.Kind != KeyUp || e.Code != 30 {
		t.Fatalf("key %+v, not KEY_A up", e)
	}
	// Ctrl whose release the desktop kept (its shortcut, Ctrl+Space): the
	// next key says it is up, and the guest is told so first.
	on(func() {
		v.key(29+8, true, 0)
		v.key(30+8, true, 0)
		v.key(30+8, false, 0)
	})
	for _, want := range []Event{{Kind: KeyDown, Code: 29}, {Kind: KeyUp, Code: 29}, {Kind: KeyDown, Code: 30}, {Kind: KeyUp, Code: 30}} {
		if e := next("ctrl"); e.Kind != want.Kind || e.Code != want.Code {
			t.Fatalf("ctrl: %+v, not %+v", e, want)
		}
	}
	// Ctrl held: X says so, and it stays down.
	on(func() {
		v.key(29+8, true, 0)
		v.key(30+8, true, xControl)
		v.key(30+8, false, xControl)
		v.key(29+8, false, xControl)
	})
	for _, want := range []Event{{Kind: KeyDown, Code: 29}, {Kind: KeyDown, Code: 30}, {Kind: KeyUp, Code: 30}, {Kind: KeyUp, Code: 29}} {
		if e := next("ctrl held"); e.Kind != want.Kind || e.Code != want.Code {
			t.Fatalf("ctrl held: %+v, not %+v", e, want)
		}
	}
	// Home on the toolbar: down while the mouse's button is.
	var home image.Point
	on(func() {
		for i, it := range toolbarItems {
			if it.key == KeyHome {
				home = v.lay.buttons[i].Min.Add(v.lay.buttons[i].Size().Div(2))
			}
		}
		v.button(1, true, float64(home.X), float64(home.Y), 0)
	})
	if e := next("home"); e.Kind != KeyDown || e.Code != KeyHome {
		t.Fatalf("home %+v", e)
	}
	on(func() { v.button(1, false, float64(home.X), float64(home.Y), 0) })
	if e := next("home up"); e.Kind != KeyUp || e.Code != KeyHome {
		t.Fatalf("home up %+v", e)
	}
	// Devices: a dialog of what the screen said, which Enter closes.
	var dlg dialogBox
	on(func() {
		v.key(23+8, true, xControl|xShift) // Ctrl+Shift+I
		dlg = v.ui.dlg
		v.key(28+8, true, 0)
	})
	if dlg.title != "Devices" || len(dlg.text) != 2 || dlg.text[1] != "sound: speaker" {
		t.Errorf("devices' dialog %+v", dlg)
	}
	on(func() {
		if v.ui.dialog {
			t.Error("Enter did not close the dialog")
		}
	})
	// The touchpad scrolls down: a finger that goes up, and leaves.
	on(func() { v.scroll(0, 1.5, float64(mid.X), float64(mid.Y), false, false) })
	down, move := next("scroll down"), next("scroll move")
	if down.Kind != TouchDown || move.Kind != TouchMove || move.Y >= down.Y || move.X != down.X {
		t.Fatalf("scroll: %+v then %+v", down, move)
	}
	if e := next("scroll's end"); e.Kind != TouchUp {
		t.Fatalf("scroll's end %+v", e)
	}
	// Two notches of a wheel: one finger that goes up in 8 steps, and leaves
	// where it stopped, a while later (Android flings nothing).
	start := time.Now()
	on(func() {
		v.scroll(0, 1, float64(mid.X), float64(mid.Y), false, true)
		v.scroll(0, 1, float64(mid.X), float64(mid.Y), false, true)
	})
	down = next("wheel down")
	var moves []Event
	for range 8 {
		moves = append(moves, next("wheel move"))
	}
	up := next("wheel's end")
	last := down
	for _, m := range moves {
		if m.Kind != TouchMove || m.Y >= last.Y || m.X != down.X {
			t.Fatalf("wheel: %+v after %+v", m, last)
		}
		last = m
	}
	if down.Kind != TouchDown || up.Kind != TouchUp || up.Y != last.Y || time.Since(start) < dragIdle {
		t.Fatalf("wheel's end %+v after %v", up, time.Since(start))
	}
	// A pinch in: two fingers that come together (out, they could leave a
	// small screen on a display of scale 2, and stop at its edges).
	on(func() {
		v.gesturePinch(xiPinchBegin, float64(mid.X), float64(mid.Y), 0, 0, 1, false)
		v.gesturePinch(xiPinchUpdate, float64(mid.X), float64(mid.Y), 0, 0, 0.3, false)
		v.gesturePinch(xiPinchEnd, float64(mid.X), float64(mid.Y), 0, 0, 0.3, false)
	})
	var evs []Event
	for range 6 {
		evs = append(evs, next("pinch"))
	}
	if evs[0].Kind != TouchDown || evs[1].Kind != TouchDown || evs[0].Slot != 0 || evs[1].Slot != 1 ||
		evs[2].Kind != TouchMove || evs[3].Kind != TouchMove || evs[3].X-evs[2].X >= evs[1].X-evs[0].X ||
		evs[4].Kind != TouchUp || evs[5].Kind != TouchUp {
		t.Fatalf("pinch: %+v", evs)
	}

	testClipboard(t, s, v, on, ime)
	testIBus(t, s, v, on, ime, input)

	s.Show(&Frame{Buffer: xbgr, Format: XBGR8888, Width: w, Height: h, Pitch: 4 * w})
	colors("XBGR", upright)
	// Turned left: the screen's top is on the left of the window.
	on(func() { v.c.Rotate(Rotation90) })
	colors("turned", map[[2]float64][3]uint8{{0.25, 0.75}: red, {0.25, 0.25}: green, {0.75, 0.75}: blue, {0.75, 0.25}: white})
	var lay layout
	on(func() { lay = v.lay })
	if lay.screen.Dx() <= lay.screen.Dy() {
		t.Errorf("turned, the screen is %v", lay.screen)
	}

	s.Close()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatalf("viewer: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("viewer still open")
	}
}

// testClipboard has another X client copy and paste with the viewer.
func testClipboard(t *testing.T, s *Server, v *view, on func(func()), ime chan []byte) {
	t.Helper()
	x, err := openX()
	if err != nil {
		t.Fatal(err)
	}
	defer x.close()
	win := x.createWindow("bacon test's other", 10, 10, 1, 1)
	var got []string
	other := xclip{x: x, win: win, onText: func(s string) { got = append(got, s) }}
	// pump handles the other's events until done.
	pump := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
			if e, b := x.event(); e != 0 {
				other.handle(b[0]&0x7f, b)
				x.free(e)
				continue
			}
			if done() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("no %s", what)
	}

	// The device's clipboard: X's, which the other pastes.
	s.IME(append([]byte{IMEClip}, "デバイスの😀"...))
	on(func() {})
	var owns bool
	for deadline := time.Now().Add(10 * time.Second); !owns && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		on(func() { owns = v.ime.clip.owns })
	}
	other.ask(0)
	pump("paste of the device's clipboard", func() bool { return len(got) > 0 })
	if got[0] != "デバイスの😀" {
		t.Fatalf("the other pasted %q", got[0])
	}

	// The other copies; the window gets the keyboard: the device gets it.
	other.set("ホストの", 0)
	pump("the viewer letting go of the clipboard", func() bool {
		var owns bool
		on(func() { owns = v.ime.clip.owns })
		return !owns
	})
	on(func() { v.windowFocus(true) })
	var m []byte
	pump("the computer's clipboard in the device", func() bool {
		select {
		case m = <-ime:
			return true
		default:
			return false
		}
	})
	if string(m) != "\x05ホストの" {
		t.Fatalf("to the device's input method: %q", m)
	}
}

// testIBus types "a" and Return with IBus's engine of
// BACON_TEST_IBUS_ENGINE, which must compose and commit "あ" (mozc-on).
func testIBus(t *testing.T, s *Server, v *view, on func(func()), ime chan []byte, input chan Event) {
	t.Helper()
	engine := os.Getenv("BACON_TEST_IBUS_ENGINE")
	if engine == "" {
		return
	}
	var ic *ibus
	for deadline := time.Now().Add(10 * time.Second); ic == nil && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		on(func() { ic = v.ime.ic })
	}
	if ic == nil {
		t.Fatal("no IBus")
	}
	if err := ic.conn.Object("org.freedesktop.IBus", "/org/freedesktop/IBus").Call("org.freedesktop.IBus.SetGlobalEngine", 0, engine).Err; err != nil {
		t.Fatalf("IBus's engine %s: %v", engine, err)
	}
	s.IME([]byte{IMEFocus, 1, 0, 0, 0})
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		var f bool
		on(func() { f = v.ime.icFocus })
		if f {
			break
		}
	}
	drain := func() {
		for {
			select {
			case <-ime:
			default:
				return
			}
		}
	}
	drain()
	on(func() { v.key(38, true, 0); v.key(38, false, 0) }) // a
	on(func() { v.key(36, true, 0); v.key(36, false, 0) }) // Return
	var msgs []string
	for deadline := time.After(10 * time.Second); !slices.Contains(msgs, "\x02あ"); {
		select {
		case m := <-ime:
			msgs = append(msgs, string(m))
		case e := <-input:
			t.Fatalf("a key IBus took went to the keyboard: %+v (to the input method: %q)", e, msgs)
		case <-deadline:
			t.Fatalf("to the device's input method: %q, no commit of あ", msgs)
		}
	}
	if !slices.Contains(msgs, "\x01あ") {
		t.Errorf("to the device's input method: %q, no composition of あ", msgs)
	}
	t.Logf("IBus through %s: %q", ic.via, msgs)
	s.IME([]byte{IMEFocus, 0, 0, 0, 0})
	on(func() {})
}
