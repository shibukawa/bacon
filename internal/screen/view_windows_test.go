package screen

import (
	"fmt"
	"image"
	"image/png"
	"math"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// TestView opens the viewer's window (in another process) on a screen of
// quadrants: red, green, blue, white. The viewer takes a picture of its
// window from the desktop and checks the colors, for an XRGB buffer and then
// an XBGR one, and turned left. It sends itself a click into the middle, the
// key A, a notch of the wheel, a pinch (Ctrl and the wheel), the Power
// button and Rotate Left, which come back here as touches, keys and a
// rotation; then a frame comes while it is minimized, which it shows once
// restored. Then the device has an editor: the key B is text, Return a key,
// an input method's composition and result go to the device's input method,
// and the clipboards go both ways (the viewer puts back what the clipboard
// had). It opens a window on the desktop, so it only runs with
// BACON_TEST_VIEWER=1; BACON_VIEW_PNG=PATH keeps the pictures.
func TestView(t *testing.T) {
	if os.Getenv("BACON_TEST_VIEWER") == "" {
		t.Skip("opens a window: set BACON_TEST_VIEWER=1")
	}
	const w, h = 200, 400
	name := fmt.Sprintf("com.github.shibukawa.bacon.screen.viewtest.%d", os.Getpid())
	s := NewServer(Mode{Width: w, Height: h, DPI: 160, Refresh: 60})
	input := make(chan Event, 64)
	s.OnInput = func(e Event) { input <- e }
	rotated := make(chan int, 4)
	s.OnRotate = func(r int) { rotated <- r }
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
		px := pixels(b.Host, w*h)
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
					px[y*w+x] = r<<16 | g<<8 | bl // X is 0 here too
				}
			}
		}
		return b
	}
	xrgb, xbgr := quadrants(false), quadrants(true)
	defer xrgb.Free()
	defer xbgr.Free()
	s.Show(&Frame{Buffer: xrgb, Format: XRGB8888, Width: w, Height: h, Pitch: 4 * w})

	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "BACON_VIEW_CHILD="+name)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	defer cmd.Process.Kill()
	next := func(what string) Event {
		select {
		case e := <-input:
			return e
		case err := <-exited:
			t.Fatalf("viewer ended (%v) before %s", err, what)
		case <-time.After(30 * time.Second):
			t.Fatalf("no %s", what)
		}
		return Event{}
	}
	near := func(e Event, x, y float64) bool {
		return math.Abs(float64(e.X)-x) <= 3 && math.Abs(float64(e.Y)-y) <= 3
	}
	// The click, once the XRGB frame looked right.
	if e := next("touch"); e.Kind != TouchDown || !near(e, w/2, h/2) {
		t.Fatalf("touch %+v, not at %d,%d", e, w/2, h/2)
	}
	for e := next("end of touch"); e.Kind != TouchUp; e = next("end of touch") {
	}
	s.Show(&Frame{Buffer: xbgr, Format: XBGR8888, Width: w, Height: h, Pitch: 4 * w})
	if e := next("key"); e.Kind != KeyDown || e.Code != 30 {
		t.Fatalf("key %+v, not KEY_A", e)
	}
	if e := next("key up"); e.Kind != KeyUp || e.Code != 30 {
		t.Fatalf("key %+v, not KEY_A up", e)
	}
	// The wheel, a notch down: a finger from the middle up, then lifted.
	down := next("wheel")
	if down.Kind != TouchDown || !near(down, w/2, h/2) {
		t.Fatalf("wheel: %+v", down)
	}
	moved := next("wheel's move")
	if moved.Kind != TouchMove || moved.Slot != down.Slot || moved.Y >= down.Y-5 || math.Abs(float64(moved.X-down.X)) > 1 {
		t.Fatalf("wheel's move %+v after %+v", moved, down)
	}
	if e := next("wheel's end"); e.Kind != TouchUp || e.Slot != down.Slot {
		t.Fatalf("wheel's end %+v", e)
	}
	// The pinch, two notches apart: two fingers about the middle that go
	// apart.
	a, b := next("pinch"), next("pinch")
	if a.Kind != TouchDown || b.Kind != TouchDown || a.Slot == b.Slot || a.X >= w/2 || b.X <= w/2 || a.Y != b.Y {
		t.Fatalf("pinch begins with %+v, %+v", a, b)
	}
	gap := b.X - a.X
	var last [2]Event
	for ups := 0; ups < 2; {
		e := next("pinch")
		switch e.Kind {
		case TouchMove:
			last[e.Slot&1] = e
		case TouchUp:
			ups++
		default:
			t.Fatalf("pinch: %+v", e)
		}
	}
	if d := last[b.Slot&1].X - last[a.Slot&1].X; d <= gap {
		t.Fatalf("the fingers of the pinch are %d apart, %d at first", d, gap)
	}
	// The toolbar's Power.
	if e := next("power"); e.Kind != KeyDown || e.Code != KeyPower {
		t.Fatalf("power %+v", e)
	}
	if e := next("power up"); e.Kind != KeyUp || e.Code != KeyPower {
		t.Fatalf("power %+v", e)
	}
	// Rotate Left, then a click at the window's top left quarter: the
	// screen's top right one.
	select {
	case r := <-rotated:
		if r != Rotation90 {
			t.Fatalf("rotated to %d", r)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("not rotated")
	}
	if e := next("touch, turned"); e.Kind != TouchDown || !near(e, 0.75*(w-1), 0.25*(h-1)) {
		t.Fatalf("touch %+v, turned", e)
	}
	for e := next("end of touch"); e.Kind != TouchUp; e = next("end of touch") {
	}
	// A frame while the window is minimized, which it shows once restored.
	if e := next("minimized"); e.Kind != KeyDown || e.Code != 1 {
		t.Fatalf("not minimized: %+v", e)
	}
	next("minimized")
	select {
	case <-s.Show(&Frame{Buffer: xrgb, Format: XRGB8888, Width: w, Height: h, Pitch: 4 * w}):
	case <-time.After(5 * time.Second):
		t.Fatal("no flip while minimized")
	}
	// The device has an editor. The computer's clipboard goes to the device
	// on the way (IMEClipSet): what it has, until the viewer puts its own.
	s.IME([]byte{IMEFocus, 1, 0, 0, 0})
	nextIME := func(want string) {
		for {
			select {
			case m := <-ime:
				if strings.EqualFold(string(m), want) { // B: with Caps Lock too
					return
				}
				if m[0] != IMEClipSet {
					t.Fatalf("to the device's input method: %q, want %q", m, want)
				}
			case err := <-exited:
				t.Fatalf("viewer ended (%v) before %q", err, want)
			case <-time.After(30 * time.Second):
				t.Fatalf("no %q", want)
			}
		}
	}
	nextIME("\x02b")
	if e := next("Return"); e.Kind != KeyDown || e.Code != 28 {
		t.Fatalf("Return %+v (the key B went to the keyboard?)", e)
	}
	next("Return up")
	nextIME("\x01にほ")
	nextIME("\x02日本😀")
	// The clipboards, unless Windows denies the viewer the clipboard (the
	// session is locked): it says so with F12.
	clipboard := true
	select {
	case e := <-input:
		if e.Kind != KeyDown || e.Code != 88 {
			t.Fatalf("before the clipboard: %+v", e)
		}
		next("F12 up")
		t.Log("the clipboards not checked: Windows denies the clipboard (the session is locked?)")
		clipboard = false
	case <-time.After(2 * time.Second):
	}
	if clipboard {
		nextIME("\x05コピー\nです")
		s.IME(append([]byte{IMEClip}, "アンドロイド\nから"...))
		if e := next("the device's clipboard on the computer's"); e.Kind != KeyDown || e.Code != 1 {
			t.Fatalf("not the device's clipboard: %+v", e)
		}
	}
	s.Close()
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("viewer: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("viewer still open")
	}
}

func TestMain(m *testing.M) {
	if name := os.Getenv("BACON_VIEW_CHILD"); name != "" {
		winTestHook = checkView
		if err := View(name, "bacon test", Options{}); err != nil {
			fmt.Println("view:", err)
			os.Exit(1)
		}
		os.Exit(viewResult)
	}
	os.Exit(m.Run())
}

var viewResult = 0

func viewFail(f string, args ...any) {
	fmt.Fprintf(os.Stderr, "viewer: "+f+"\n", args...)
	os.Exit(1)
}

var (
	pGetDC              = user32.NewProc("GetDC")
	pReleaseDC          = user32.NewProc("ReleaseDC")
	pClientToScreen     = user32.NewProc("ClientToScreen")
	pCreateCompatibleDC = gdi32.NewProc("CreateCompatibleDC")
	pCreateDIBSection   = gdi32.NewProc("CreateDIBSection")
	pDeleteDC           = gdi32.NewProc("DeleteDC")
	pGdiFlush           = gdi32.NewProc("GdiFlush")
)

// checkView runs in the viewer, beside the window's thread.
func checkView(v *winView) {
	onWindow := func(f func()) {
		done := make(chan struct{})
		v.onWindow(func() { f(); close(done) })
		<-done
	}
	waitFor := func(what string, cond func() bool) {
		for i := 0; ; i++ {
			ok := false
			onWindow(func() { ok = cond() })
			if ok {
				break
			}
			if i > 300 {
				viewFail("no %s", what)
			}
			time.Sleep(20 * time.Millisecond)
		}
		time.Sleep(500 * time.Millisecond) // for the compositor to have it
	}
	// On top, for the pictures.
	pSetWindowPos.Call(v.main, ^uintptr(0) /* HWND_TOPMOST */, 0, 0, 0, 0, 0x1|0x2 /* no size, no move */)
	middle := func(fx, fy float64) uintptr {
		var c winRect
		pGetClientRect.Call(v.scr, uintptr(unsafe.Pointer(&c)))
		return uintptr(uint16(int16(fx*float64(c.w())))) | uintptr(uint16(int16(fy*float64(c.h()))))<<16
	}
	desktop := func(fx, fy float64) uintptr { // the same point, on the desktop
		var c winRect
		pGetClientRect.Call(v.scr, uintptr(unsafe.Pointer(&c)))
		p := winPoint{int32(fx * float64(c.w())), int32(fy * float64(c.h()))}
		pClientToScreen.Call(v.scr, uintptr(unsafe.Pointer(&p)))
		return uintptr(uint16(int16(p.X))) | uintptr(uint16(int16(p.Y)))<<16
	}
	waitFor("XRGB frame", func() bool { return v.cur.ID != 0 && v.cur.Format == XRGB8888 })
	onWindow(func() {
		checkColors(v, "XRGB")
		if os.Getenv("BACON_VIEW_VERBOSE") != "" {
			fmt.Fprintf(os.Stderr, "viewer: %s, buffer imported: %v\n", v.r.name, v.r.imported(v.cur.ID))
		}
	})
	pPostMessage.Call(v.scr, wmLButtonDown, 1, middle(0.5, 0.5))
	pPostMessage.Call(v.scr, wmLButtonUp, 0, middle(0.5, 0.5))
	waitFor("XBGR frame", func() bool { return v.cur.Format == XBGR8888 })
	onWindow(func() { checkColors(v, "XBGR") })
	pPostMessage.Call(v.scr, wmKeyDown, 'A', 1|0x1e<<16)
	pPostMessage.Call(v.scr, wmKeyUp, 'A', 1|0x1e<<16|3<<30)
	time.Sleep(100 * time.Millisecond)
	// A notch down (negative), then a pause: the finger lifts.
	pPostMessage.Call(v.scr, wmMouseWheel, uintptr(uint16(0xffff-120+1))<<16, desktop(0.5, 0.5))
	time.Sleep(400 * time.Millisecond)
	const mkControl = 0x8
	for range 2 {
		pPostMessage.Call(v.scr, wmMouseWheel, 120<<16|mkControl, desktop(0.5, 0.5))
	}
	time.Sleep(500 * time.Millisecond)
	pPostMessage.Call(v.main, wmCommand, uintptr(cmdBase+actionIndex("Power")), 0)
	time.Sleep(100 * time.Millisecond)
	pPostMessage.Call(v.main, wmCommand, uintptr(cmdBase+actionIndex("Rotate Left")), 0)
	waitFor("rotation", func() bool { return v.rot == Rotation90 })
	onWindow(func() {
		var c winRect
		pGetClientRect.Call(v.scr, uintptr(unsafe.Pointer(&c)))
		if c.w() <= c.h() {
			viewFail("turned left, the screen is %dx%d", c.w(), c.h())
		}
		checkColors(v, "XBGR-turned")
	})
	pPostMessage.Call(v.scr, wmLButtonDown, 1, middle(0.25, 0.25))
	pPostMessage.Call(v.scr, wmLButtonUp, 0, middle(0.25, 0.25))
	time.Sleep(100 * time.Millisecond)
	onWindow(func() { pShowWindow.Call(v.main, 6) }) // SW_MINIMIZE
	// Escape, to say so.
	pPostMessage.Call(v.scr, wmKeyDown, 0x1b, 1|0x01<<16)
	pPostMessage.Call(v.scr, wmKeyUp, 0x1b, 1|0x01<<16|3<<30)
	waitFor("XRGB frame, minimized", func() bool { return v.cur.Format == XRGB8888 })
	onWindow(func() { pShowWindow.Call(v.main, 9) }) // SW_RESTORE
	time.Sleep(300 * time.Millisecond)
	onWindow(func() { checkColors(v, "XRGB-restored") })
	checkIME(v, onWindow, waitFor)
}

// checkIME: the device has an editor (TestView's s.IME). The key B makes
// text, Return goes as it is; then the input method's messages, as an input
// method sends them; then the clipboards, put back at the end.
func checkIME(v *winView, onWindow func(func()), waitFor func(string, func() bool)) {
	waitFor("an editor in the device", func() bool { return v.ime.focus })
	onWindow(func() {
		h, _, _ := pImmGetContext.Call(v.scr)
		if h == 0 {
			viewFail("no input context with an editor in the device")
		}
		pImmReleaseContext.Call(v.scr, h)
	})
	pPostMessage.Call(v.scr, wmKeyDown, 'B', 1|0x30<<16)
	pPostMessage.Call(v.scr, wmKeyUp, 'B', 1|0x30<<16|3<<30)
	time.Sleep(50 * time.Millisecond) // typed: B's WM_CHAR before Return
	pPostMessage.Call(v.scr, wmKeyDown, 0x0d, 1|0x1c<<16)
	pPostMessage.Call(v.scr, wmKeyUp, 0x0d, 1|0x1c<<16|3<<30)
	time.Sleep(100 * time.Millisecond)
	onWindow(func() {
		comp := map[uint32]string{gcsCompStr: "にほ"}
		v.ime.compString = func(_ uintptr, kind uint32) (string, bool) { return comp[kind], true }
		defer func() { v.ime.compString = nil }()
		pSendMessage.Call(v.scr, wmIMEStartComposition, 0, 0)
		pSendMessage.Call(v.scr, wmIMEComposition, 0, gcsCompStr)
		comp[gcsCompStr], comp[gcsResultStr] = "", "日本😀"
		pSendMessage.Call(v.scr, wmIMEComposition, 0, gcsResultStr)
		pSendMessage.Call(v.scr, wmIMEEndComposition, 0, 0)
		if v.ime.marked != "" {
			viewFail("still composing %q", v.ime.marked)
		}
	})
	clip := func() (s string) {
		onWindow(func() {
			if v.openClipboard() {
				s, _ = clipboardText()
				pCloseClipboard.Call()
			}
		})
		return s
	}
	if r, _, err := pOpenClipboard.Call(0); r == 0 && err == windows.ERROR_ACCESS_DENIED {
		pPostMessage.Call(v.scr, wmKeyDown, 0x7b, 1|0x58<<16) // F12: not checked
		pPostMessage.Call(v.scr, wmKeyUp, 0x7b, 1|0x58<<16|3<<30)
		return
	} else if r != 0 {
		pCloseClipboard.Call()
	}
	saved := clip()
	defer onWindow(func() { v.setClipboard(saved) })
	onWindow(func() {
		v.setClipboard("コピー\nです")
		v.ime.clipSeq = 0 // as if another program put it
	})
	pPostMessage.Call(v.main, wmActivate, 1 /* WA_ACTIVE */, 0)
	waitFor("the device's clipboard", func() bool { return v.ime.clipSeq != 0 && clipNow() == "アンドロイド\r\nから" })
	// Escape, to say so: a key, not text.
	pPostMessage.Call(v.scr, wmKeyDown, 0x1b, 1|0x01<<16)
	pPostMessage.Call(v.scr, wmKeyUp, 0x1b, 1|0x01<<16|3<<30)
}

// clipNow is the clipboard's text, on the window's thread.
func clipNow() string {
	if r, _, _ := pOpenClipboard.Call(0); r == 0 {
		return ""
	}
	defer pCloseClipboard.Call()
	s, _ := clipboardText()
	return s
}

// checkColors takes the picture that the viewer hands to the compositor
// (its swapchain's image: the desktop has none while the session is
// locked) and looks at the middle of each quadrant, turned as the device
// is.
func checkColors(v *winView, what string) {
	v.r.capture.on = true
	v.draw(nil)
	v.r.capture.on = false
	iw, ih := int(v.r.capture.w), int(v.r.capture.h)
	if iw == 0 || len(v.r.capture.pixels) < 4*iw*ih {
		viewFail("%s: no picture", what)
	}
	img := image.NewRGBA(image.Rect(0, 0, iw, ih))
	src := v.r.capture.pixels
	for i := 0; i < iw*ih; i++ {
		r, g, b := src[4*i+2], src[4*i+1], src[4*i]
		if v.r.format == fmtR8G8B8A8Unorm {
			r, b = b, r
		}
		img.Pix[4*i], img.Pix[4*i+1], img.Pix[4*i+2], img.Pix[4*i+3] = r, g, b, 255
	}
	if path := os.Getenv("BACON_VIEW_PNG"); path != "" {
		savePNG(img, path+"-"+what+".png")
		if tb := toolbarPicture(v); tb != nil {
			savePNG(tb, path+"-toolbar.png")
		}
	}
	want := [4][3]uint8{{255, 0, 0}, {0, 255, 0}, {0, 0, 255}, {255, 255, 255}}
	for _, p := range [4][2]float64{{0.25, 0.25}, {0.75, 0.25}, {0.25, 0.75}, {0.75, 0.75}} {
		sx, sy := screenPoint(v.rot, p[0], p[1])
		q := 0
		if sx > 0.5 {
			q++
		}
		if sy > 0.5 {
			q += 2
		}
		px := img.RGBAAt(int(p[0]*float64(iw)), int(p[1]*float64(ih)))
		near := func(a, b uint8) bool { return math.Abs(float64(a)-float64(b)) < 40 }
		if !near(px.R, want[q][0]) || !near(px.G, want[q][1]) || !near(px.B, want[q][2]) {
			viewFail("%s: the window at %v is %d,%d,%d, not %v (quadrant %d; picture %dx%d)", what, p, px.R, px.G, px.B, want[q], q, iw, ih)
		}
	}
}

func savePNG(img image.Image, path string) {
	if f, err := os.Create(path); err == nil {
		png.Encode(f, img)
		f.Close()
	}
}

// toolbarPicture draws the toolbar's buttons into a picture, the first
// one pressed.
func toolbarPicture(v *winView) *image.RGBA {
	tw, btn, pad := v.scale(toolW), v.scale(toolBtn), v.scale(toolPadW)
	h := pad + int32(len(v.buttons))*(btn+pad)
	screen, _, _ := pGetDC.Call(0)
	defer pReleaseDC.Call(0, screen)
	mem, _, _ := pCreateCompatibleDC.Call(screen)
	defer pDeleteDC.Call(mem)
	bmp, bits := dib(mem, tw, h)
	if bmp == 0 {
		return nil
	}
	defer pDeleteObject.Call(bmp)
	old, _, _ := pSelectObject.Call(mem, bmp)
	defer pSelectObject.Call(mem, old)
	all := winRect{0, 0, tw, h}
	pFillRect.Call(mem, uintptr(unsafe.Pointer(&all)), v.brush)
	for i, it := range winToolbar {
		y := pad + int32(i)*(btn+pad)
		d := drawItemStruct{ctlID: uint32(cmdBase + actionIndex(it.action)), hdc: mem, rc: winRect{(tw - btn) / 2, y, (tw-btn)/2 + btn, y + btn}}
		if i == 0 {
			d.itemState = 1
		}
		v.drawButton(&d)
	}
	pGdiFlush.Call()
	return toImage(bits, tw, h)
}

func dib(dc uintptr, w, h int32) (bmp, bits uintptr) {
	bi := struct {
		size                 uint32
		width, height        int32
		planes, bitCount     uint16
		compression, sizeImg uint32
		xppm, yppm           int32
		used, important      uint32
	}{width: w, height: -h, planes: 1, bitCount: 32}
	bi.size = uint32(unsafe.Sizeof(bi))
	bmp, _, _ = pCreateDIBSection.Call(dc, uintptr(unsafe.Pointer(&bi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	return bmp, bits
}

func toImage(bits uintptr, w, h int32) *image.RGBA {
	src := memAt(bits, uint64(w)*uint64(h)*4)
	img := image.NewRGBA(image.Rect(0, 0, int(w), int(h)))
	for i := 0; i < int(w*h); i++ {
		img.Pix[4*i], img.Pix[4*i+1], img.Pix[4*i+2], img.Pix[4*i+3] = src[4*i+2], src[4*i+1], src[4*i], 255
	}
	return img
}
