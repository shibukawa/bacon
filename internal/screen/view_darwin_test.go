//go:build darwin && arm64

package screen

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// TestView opens the viewer's window (in another process, on its main
// thread) on a screen of quadrants: red, green, blue, white. The viewer
// takes a picture of its own window and checks the colors, for an XRGB
// buffer and then an XBGR one; it clicks into the middle and types "a",
// which come back here as a touch and KEY_A. It opens a window on the
// screen, so it only runs with BACON_TEST_VIEWER=1.
func TestView(t *testing.T) {
	if os.Getenv("BACON_TEST_VIEWER") == "" {
		t.Skip("opens a window: set BACON_TEST_VIEWER=1")
	}
	const w, h = 200, 400
	name := fmt.Sprintf("com.github.shibukawa.bacon.screen.viewtest.%d", os.Getpid())
	s := NewServer(Mode{Width: w, Height: h, DPI: 160, Refresh: 60})
	input := make(chan Event, 16)
	s.OnInput = func(e Event) { input <- e }
	ime := make(chan []byte, 16)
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
	// The viewer clicks once the XRGB frame looked right.
	if e := next("touch"); e.Kind != TouchDown || math.Abs(float64(e.X-w/2)) > 2 || math.Abs(float64(e.Y-h/2)) > 2 {
		t.Fatalf("touch %+v, not at %d,%d", e, w/2, h/2)
	}
	for e := next("end of touch"); e.Kind != TouchUp; e = next("end of touch") {
	}
	s.Show(&Frame{Buffer: xbgr, Format: XBGR8888, Width: w, Height: h, Pitch: 4 * w})
	if e := next("key"); e.Kind != KeyDown || e.Code != 30 {
		t.Fatalf("key %+v, not KEY_A", e)
	}
	// The device has an editor: macOS's input methods give the view text
	// (checkView plays them), which goes to the device's input method.
	s.IME([]byte{IMEFocus, 1, 0, 0, 0})
	for _, want := range []string{"\x01にほ", "\x02日本😀"} {
		select {
		case m := <-ime:
			if string(m) != want {
				t.Fatalf("to the device's input method: %q, want %q", m, want)
			}
		case err := <-exited:
			t.Fatalf("viewer ended (%v) before %q", err, want)
		case <-time.After(30 * time.Second):
			t.Fatalf("no %q", want)
		}
	}
	s.Close()
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("viewer: %v", err)
		}
	case <-time.After(10 * time.Second):
		cmd.Process.Kill()
		t.Fatal("viewer still open")
	}
}

// TestViewClose closes the viewer's window: macOS ends the process there, so
// OnClose is called before (Android sleeps then); when the screen goes, it
// is not. It opens windows, so it only runs with BACON_TEST_VIEWER=1.
func TestViewClose(t *testing.T) {
	if os.Getenv("BACON_TEST_VIEWER") == "" {
		t.Skip("opens a window: set BACON_TEST_VIEWER=1")
	}
	for _, how := range []string{"window", "screen"} {
		t.Run(how, func(t *testing.T) {
			name := fmt.Sprintf("com.github.shibukawa.bacon.screen.closetest.%d.%s", os.Getpid(), how)
			s := NewServer(Mode{Width: 100, Height: 100, DPI: 160, Refresh: 60})
			if err := s.Listen(name); err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			cmd := exec.Command(os.Args[0], "-test.run=^$")
			cmd.Env = append(os.Environ(), "BACON_VIEW_CHILD="+name, "BACON_VIEW_CLOSE="+how)
			cmd.Stderr = os.Stderr
			out := make(chan []byte, 1)
			go func() { b, _ := cmd.Output(); out <- b }()
			if how == "screen" {
				time.Sleep(2 * time.Second)
				s.Close()
			}
			select {
			case b := <-out:
				if got, want := string(b), map[string]string{"window": "closed\n", "screen": ""}[how]; got != want {
					t.Fatalf("viewer said %q, want %q", got, want)
				}
			case <-time.After(20 * time.Second):
				cmd.Process.Kill()
				t.Fatal("viewer still open")
			}
		})
	}
}

func init() {
	if os.Getenv("BACON_VIEW_CHILD") != "" {
		runtime.LockOSThread() // View is on the main thread
	}
}

func TestMain(m *testing.M) {
	if name := os.Getenv("BACON_VIEW_CHILD"); name != "" {
		testHook = checkView
		o := Options{}
		if how := os.Getenv("BACON_VIEW_CLOSE"); how != "" {
			testHook = nil
			if how == "window" {
				testHook = func(v *view) {
					time.Sleep(time.Second)
					v.onMain(func() { v.win.Send(objc.RegisterName("performClose:"), objc.ID(0)) })
				}
			}
			o.OnClose = func() { fmt.Println("closed") }
		}
		if err := View(name, "bacon test", o); err != nil {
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
	viewResult = 1
	os.Exit(1)
}

// checkView runs in the viewer, beside its main thread.
func checkView(v *view) {
	onMain := func(f func()) {
		done := make(chan struct{})
		v.onMain(func() { f(); close(done) })
		<-done
	}
	waitFor := func(what string, cond func() bool) {
		for i := 0; ; i++ {
			ok := false
			onMain(func() { ok = cond() })
			if ok {
				break
			}
			if i > 300 {
				viewFail("no %s", what)
			}
			time.Sleep(20 * time.Millisecond)
		}
		time.Sleep(300 * time.Millisecond) // for the window server to have it
	}
	waitFor("XRGB frame", func() bool { return v.cur != 0 && v.swapped == 0 })
	onMain(func() { checkColors(v, "XRGB") })
	onMain(func() {
		click(v, 1) // left mouse down
		click(v, 2) // left mouse up
	})
	waitFor("XBGR frame", func() bool { return v.swapped == 1 })
	onMain(func() { checkColors(v, "XBGR") })
	onMain(func() { checkFilter(v) })
	onMain(func() { typeKey(v) })
	waitFor("an editor in the device", func() bool { return v.ime.focus })
	onMain(func() { playIME(v) })
}

// playIME does what macOS's text system does with an input method: the
// view must be an NSTextInputClient, and take composed and committed text.
func playIME(v *view) {
	if p := objc.GetProtocol("NSTextInputClient"); !objc.Send[bool](v.nv, objc.RegisterName("conformsToProtocol:"), p) {
		viewFail("the view is no NSTextInputClient")
	}
	if v.nv.Send(objc.RegisterName("inputContext")) == 0 {
		viewFail("the view has no input context")
	}
	none := nsRange{Loc: nsNotFound}
	v.nv.Send(objc.RegisterName("setMarkedText:selectedRange:replacementRange:"), nsString("にほ"), nsRange{Loc: 2}, none)
	if !objc.Send[bool](v.nv, objc.RegisterName("hasMarkedText")) {
		viewFail("no marked text after setMarkedText")
	}
	if r := objc.Send[nsRect](v.nv, objc.RegisterName("firstRectForCharacterRange:actualRange:"), nsRange{}, uintptr(0)); r.Size.H <= 0 {
		viewFail("firstRectForCharacterRange: %+v", r)
	}
	v.nv.Send(objc.RegisterName("insertText:replacementRange:"), nsString("日本😀"), none)
	if objc.Send[bool](v.nv, objc.RegisterName("hasMarkedText")) {
		viewFail("marked text after insertText")
	}
}

type cgRect struct {
	X, Y, W, H float64
}

var (
	windowListImage func(r cgRect, opt, id, imageOpt uint32) uintptr
	imageWidth      func(uintptr) uint64
	imageHeight     func(uintptr) uint64
	imageBPR        func(uintptr) uint64
	imageBPP        func(uintptr) uint64
	imageInfo       func(uintptr) uint32
	imageProvider   func(uintptr) uintptr
	providerCopy    func(uintptr) uintptr
	dataPtr         func(uintptr) uintptr
	dataLen         func(uintptr) int64
)

// checkColors takes a picture of the window and looks at the middle of
// each quadrant.
func checkColors(v *view, what string) {
	cg, err := purego.Dlopen("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		viewFail("%v", err)
	}
	cf, _ := purego.Dlopen(cfPath, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	purego.RegisterLibFunc(&windowListImage, cg, "CGWindowListCreateImage")
	purego.RegisterLibFunc(&imageWidth, cg, "CGImageGetWidth")
	purego.RegisterLibFunc(&imageHeight, cg, "CGImageGetHeight")
	purego.RegisterLibFunc(&imageBPR, cg, "CGImageGetBytesPerRow")
	purego.RegisterLibFunc(&imageBPP, cg, "CGImageGetBitsPerPixel")
	purego.RegisterLibFunc(&imageInfo, cg, "CGImageGetBitmapInfo")
	purego.RegisterLibFunc(&imageProvider, cg, "CGImageGetDataProvider")
	purego.RegisterLibFunc(&providerCopy, cg, "CGDataProviderCopyData")
	purego.RegisterLibFunc(&dataPtr, cf, "CFDataGetBytePtr")
	purego.RegisterLibFunc(&dataLen, cf, "CFDataGetLength")

	num := uint32(objc.Send[int64](v.win, objc.RegisterName("windowNumber")))
	if objc.Send[uint64](v.win, objc.RegisterName("occlusionState"))&2 == 0 { // NSWindowOcclusionStateVisible
		// The display sleeps or the session is locked: the window server
		// draws nothing to take a picture of.
		fmt.Fprintf(os.Stderr, "viewer: %s: colors not checked, the window is not visible\n", what)
		return
	}
	inf := math.Inf(1)
	img := windowListImage(cgRect{inf, inf, 0, 0}, 1<<3, num, 1<<0) // including the window, without its shadow
	if img == 0 {
		viewFail("CGWindowListCreateImage: no picture")
	}
	defer cfRelease(img)
	if path := os.Getenv("BACON_VIEW_PNG"); path != "" {
		savePNG(img, path+"-"+what+".png")
	}
	iw, ih, bpr := imageWidth(img), imageHeight(img), imageBPR(img)
	if imageBPP(img) != 32 {
		viewFail("picture of %d bits per pixel", imageBPP(img))
	}
	data := providerCopy(imageProvider(img))
	defer cfRelease(data)
	px := unsafe.Slice((*byte)(ptrOf(dataPtr(data))), dataLen(data))
	frame := objc.Send[nsRect](v.win, objc.RegisterName("frame"))
	content := objc.Send[nsRect](v.nv, selBounds)
	scale := float64(iw) / frame.Size.W
	top := float64(ih) - content.Size.H*scale // the title bar is above the view
	little := imageInfo(img)&0x7000 == 2<<12  // kCGBitmapByteOrder32Little: B, G, R, A
	want := [4][3]byte{{255, 0, 0}, {0, 255, 0}, {0, 0, 255}, {255, 255, 255}}
	for i, fy := range [4][2]float64{{0.25, 0.25}, {0.75, 0.25}, {0.25, 0.75}, {0.75, 0.75}} {
		x := int(fy[0] * float64(iw))
		y := int(top + fy[1]*content.Size.H*scale)
		p := px[uint64(y)*bpr+uint64(4*x):]
		r, g, b := p[0], p[1], p[2]
		if little {
			r, b = b, r
		}
		near := func(a, b byte) bool { return math.Abs(float64(a)-float64(b)) < 40 }
		if !near(r, want[i][0]) || !near(g, want[i][1]) || !near(b, want[i][2]) {
			viewFail("%s: quadrant %d is %d,%d,%d, not %v (picture %dx%d)", what, i, r, g, b, want[i], iw, ih)
		}
	}
}

// click sends the mouse event typ (1 down, 2 up) to the middle of the view.
func click(v *view, typ uint64) {
	b := objc.Send[nsRect](v.nv, selBounds)
	num := objc.Send[int64](v.win, objc.RegisterName("windowNumber"))
	e := objc.ID(objc.GetClass("NSEvent")).Send(
		objc.RegisterName("mouseEventWithType:location:modifierFlags:timestamp:windowNumber:context:eventNumber:clickCount:pressure:"),
		typ, nsPoint{X: b.Size.W / 2, Y: b.Size.H / 2}, uint64(0), float64(0), num, objc.ID(0), int64(0), int64(1), float32(1))
	v.win.Send(objc.RegisterName("sendEvent:"), e)
}

func typeKey(v *view) {
	num := objc.Send[int64](v.win, objc.RegisterName("windowNumber"))
	a := nsString("a")
	e := objc.ID(objc.GetClass("NSEvent")).Send(
		objc.RegisterName("keyEventWithType:location:modifierFlags:timestamp:windowNumber:context:characters:charactersIgnoringModifiers:isARepeat:keyCode:"),
		uint64(10), nsPoint{}, uint64(0), float64(0), num, objc.ID(0), a, a, false, uint16(0))
	v.win.Send(objc.RegisterName("sendEvent:"), e)
}

func savePNG(img uintptr, path string) {
	io, err := purego.Dlopen("/System/Library/Frameworks/ImageIO.framework/ImageIO", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return
	}
	cf, _ := purego.Dlopen(cfPath, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	var (
		urlFromPath func(alloc uintptr, p *byte, n int64, dir bool) uintptr
		cfString    func(alloc uintptr, s *byte, enc uint32) uintptr
		destCreate  func(url, typ uintptr, n uint64, opts uintptr) uintptr
		destAdd     func(d, img, props uintptr)
		destFinal   func(d uintptr) bool
	)
	purego.RegisterLibFunc(&urlFromPath, cf, "CFURLCreateFromFileSystemRepresentation")
	purego.RegisterLibFunc(&cfString, cf, "CFStringCreateWithCString")
	purego.RegisterLibFunc(&destCreate, io, "CGImageDestinationCreateWithURL")
	purego.RegisterLibFunc(&destAdd, io, "CGImageDestinationAddImage")
	purego.RegisterLibFunc(&destFinal, io, "CGImageDestinationFinalize")
	pb := append([]byte(path), 0)
	tb := append([]byte("public.png"), 0)
	url := urlFromPath(0, &pb[0], int64(len(path)), false)
	typ := cfString(0, &tb[0], 0x08000100)
	d := destCreate(url, typ, 1, 0)
	if d != 0 {
		destAdd(d, img, 0)
		destFinal(d)
		cfRelease(d)
	}
	cfRelease(url)
	cfRelease(typ)
}

// checkFilter reads back the color matrix of an RGBA frame: R from B, B
// from R, alpha 1.
func checkFilter(v *view) {
	filters := v.layer.Send(objc.RegisterName("filters"))
	f := filters.Send(objc.RegisterName("firstObject"))
	if f == 0 {
		viewFail("no filter on the layer")
	}
	get := func(key string) [4]float64 {
		vec := f.Send(objc.RegisterName("valueForKey:"), nsString(key))
		var r [4]float64
		for i, c := range []string{"X", "Y", "Z", "W"} {
			r[i] = objc.Send[float64](vec, objc.RegisterName(c))
		}
		return r
	}
	for key, want := range map[string][4]float64{
		"inputRVector": {0, 0, 1, 0}, "inputGVector": {0, 1, 0, 0}, "inputBVector": {1, 0, 0, 0},
		"inputAVector": {0, 0, 0, 0}, "inputBiasVector": {0, 0, 0, 1},
	} {
		if got := get(key); got != want {
			viewFail("%s is %v, not %v", key, got, want)
		}
	}
}
