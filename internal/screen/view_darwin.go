//go:build darwin && arm64

package screen

import (
	"errors"
	"runtime"
	"structs"
	"sync"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// The viewer of macOS: a window whose view's layer has the frame's
// IOSurface as its contents, so that nothing is copied. A Core Image color
// matrix on the layer puts R and B in their place for RGBA buffers and
// makes the screen opaque (the X of XRGB is anything). The mouse is a
// finger on the touch panel; keys go to the keyboard.

type nsPoint struct {
	_    structs.HostLayout
	X, Y float64
}

type nsSize struct {
	_    structs.HostLayout
	W, H float64
}

type nsRect struct {
	_      structs.HostLayout
	Origin nsPoint
	Size   nsSize
}

var (
	selAlloc           = objc.RegisterName("alloc")
	selInit            = objc.RegisterName("init")
	selRelease         = objc.RegisterName("release")
	selSetContents     = objc.RegisterName("setContents:")
	selSetContentsRect = objc.RegisterName("setContentsRect:")
	selSetFilters      = objc.RegisterName("setFilters:")
	selBounds          = objc.RegisterName("bounds")
	selLocation        = objc.RegisterName("locationInWindow")
	selConvertPoint    = objc.RegisterName("convertPoint:fromView:")
	selKeyCode         = objc.RegisterName("keyCode")
	selIsARepeat       = objc.RegisterName("isARepeat")
	selModifierFlags   = objc.RegisterName("modifierFlags")
	selStringUTF8      = objc.RegisterName("stringWithUTF8String:")
	selTerminate       = objc.RegisterName("terminate:")
)

func nsString(s string) objc.ID {
	return objc.ID(objc.GetClass("NSString")).Send(selStringUTF8, s)
}

type view struct {
	c     *Client
	mode  Mode
	layer objc.ID
	app   objc.ID
	win   objc.ID
	nv    objc.ID
	cur   uint32 // the buffer's ID, or 0

	mu       sync.Mutex
	surfaces map[uint32]Added
	todo     []any // for the main thread
	swapped  int   // -1 unknown, 0 BGRA, 1 RGBA: the filter on the layer
	flags    uint64
}

var (
	dispatchAsync func(queue, ctx, fn uintptr)
	mainQueue     uintptr
	mainCallback  uintptr
	theView       *view

	testHook func(v *view) // started with the window (tests)
)

// onMain runs f on the main thread.
func (v *view) onMain(f func()) {
	v.mu.Lock()
	v.todo = append(v.todo, f)
	v.mu.Unlock()
	dispatchAsync(mainQueue, 0, mainCallback)
}

// View shows the screen of name in a window until the window is closed or
// the screen goes. It must run on the main thread (runtime.LockOSThread in
// an init function) and does not return before the end.
func View(name, title string) error {
	c, err := Dial(name)
	if err != nil {
		return err
	}
	defer c.Close()
	for _, lib := range []string{
		"/System/Library/Frameworks/AppKit.framework/AppKit",
		"/System/Library/Frameworks/QuartzCore.framework/QuartzCore",
		"/System/Library/Frameworks/CoreImage.framework/CoreImage",
	} {
		if _, err := purego.Dlopen(lib, purego.RTLD_NOW|purego.RTLD_GLOBAL); err != nil {
			return err
		}
	}
	sys := uintptr(purego.RTLD_DEFAULT)
	purego.RegisterLibFunc(&dispatchAsync, sys, "dispatch_async_f")
	q, err := purego.Dlsym(sys, "_dispatch_main_q")
	if err != nil {
		return err
	}
	mainQueue = q
	mainCallback = purego.NewCallback(func(uintptr) { theView.runTodo() })

	v := &view{c: c, mode: c.Mode, surfaces: map[uint32]Added{}, swapped: -1}
	theView = v
	if err := v.setup(title); err != nil {
		return err
	}
	go v.receive()
	if testHook != nil {
		go testHook(v)
	}
	v.app.Send(objc.RegisterName("run"))
	return nil
}

// receive takes what the screen sends to the main thread.
func (v *view) receive() {
	runtime.LockOSThread()
	for {
		m := v.c.Next()
		v.mu.Lock()
		v.todo = append(v.todo, m)
		v.mu.Unlock()
		dispatchAsync(mainQueue, 0, mainCallback)
		if _, ok := m.(Closed); ok {
			return
		}
	}
}

func (v *view) runTodo() {
	v.mu.Lock()
	todo := v.todo
	v.todo = nil
	v.mu.Unlock()
	var last *Show
	for _, m := range todo {
		switch m := m.(type) {
		case Added:
			v.surfaces[m.ID] = m
		case Forget:
			if s, ok := v.surfaces[m.ID]; ok {
				if v.cur == m.ID {
					v.layer.Send(selSetContents, objc.ID(0))
					v.cur = 0
				}
				Release(s.Surface)
				delete(v.surfaces, m.ID)
			}
		case Show:
			last = &m // only the newest frame matters
		case func():
			m()
		case Closed:
			v.app.Send(selTerminate, objc.ID(0))
			return
		}
	}
	if last == nil {
		return
	}
	v.show(*last)
	ca := objc.ID(objc.GetClass("CATransaction"))
	ca.Send(objc.RegisterName("flush"))
	v.c.Shown(last.Seq)
}

// show puts a frame on the layer.
func (v *view) show(m Show) {
	ca := objc.ID(objc.GetClass("CATransaction"))
	ca.Send(objc.RegisterName("begin"))
	ca.Send(objc.RegisterName("setDisableActions:"), true)
	defer ca.Send(objc.RegisterName("commit"))
	s, ok := v.surfaces[m.ID]
	if m.ID == 0 || !ok {
		v.layer.Send(selSetContents, objc.ID(0))
		v.cur = 0
		return
	}
	v.layer.Send(selSetContents, objc.ID(s.Surface))
	v.cur = m.ID
	// The part of the buffer that the frame is.
	sw, sh := float64(s.Pitch/4), float64(s.Height)
	x, y := float64(m.Offset%m.Pitch/4), float64(m.Offset/m.Pitch)
	v.layer.Send(selSetContentsRect, nsRect{Origin: nsPoint{X: x / sw, Y: y / sh}, Size: nsSize{W: float64(m.Width) / sw, H: float64(m.Height) / sh}})
	swapped := 0
	if m.Format == XBGR8888 || m.Format == ABGR8888 {
		swapped = 1
	}
	if swapped != v.swapped {
		v.setFilter(swapped == 1)
		v.swapped = swapped
	}
}

// setFilter makes the layer opaque, swapping R and B if rgba.
func (v *view) setFilter(rgba bool) {
	vec := func(x, y, z, w float64) objc.ID {
		return objc.ID(objc.GetClass("CIVector")).Send(objc.RegisterName("vectorWithX:Y:Z:W:"), x, y, z, w)
	}
	f := objc.ID(objc.GetClass("CIFilter")).Send(objc.RegisterName("filterWithName:"), nsString("CIColorMatrix"))
	if f == 0 {
		return
	}
	set := func(key string, val objc.ID) {
		f.Send(objc.RegisterName("setValue:forKey:"), val, nsString(key))
	}
	r, b := vec(1, 0, 0, 0), vec(0, 0, 1, 0)
	if rgba {
		r, b = b, r
	}
	set("inputRVector", r)
	set("inputGVector", vec(0, 1, 0, 0))
	set("inputBVector", b)
	set("inputAVector", vec(0, 0, 0, 0))
	set("inputBiasVector", vec(0, 0, 0, 1))
	arr := objc.ID(objc.GetClass("NSArray")).Send(objc.RegisterName("arrayWithObject:"), f)
	v.layer.Send(selSetFilters, arr)
}

func (v *view) setup(title string) error {
	app := objc.ID(objc.GetClass("NSApplication")).Send(objc.RegisterName("sharedApplication"))
	v.app = app
	app.Send(objc.RegisterName("setActivationPolicy:"), 0) // regular: in the Dock, with a menu

	// The menu: Quit (Cmd-Q).
	menubar := objc.ID(objc.GetClass("NSMenu")).Send(selAlloc).Send(selInit)
	appItem := objc.ID(objc.GetClass("NSMenuItem")).Send(selAlloc).Send(selInit)
	menubar.Send(objc.RegisterName("addItem:"), appItem)
	app.Send(objc.RegisterName("setMainMenu:"), menubar)
	appMenu := objc.ID(objc.GetClass("NSMenu")).Send(selAlloc).Send(selInit)
	quit := objc.ID(objc.GetClass("NSMenuItem")).Send(selAlloc).Send(objc.RegisterName("initWithTitle:action:keyEquivalent:"),
		nsString("Quit"), selTerminate, nsString("q"))
	appMenu.Send(objc.RegisterName("addItem:"), quit)
	appItem.Send(objc.RegisterName("setSubmenu:"), appMenu)

	delegate, err := delegateClass()
	if err != nil {
		return err
	}
	app.Send(objc.RegisterName("setDelegate:"), objc.ID(delegate).Send(selAlloc).Send(selInit))

	// The window: the screen's aspect, as large as fits (pixels at most
	// 1:1 on the display).
	m := v.mode
	if m.Width <= 0 || m.Height <= 0 {
		return errors.New("screen: no mode")
	}
	main := objc.ID(objc.GetClass("NSScreen")).Send(objc.RegisterName("mainScreen"))
	vis := objc.Send[nsRect](main, objc.RegisterName("visibleFrame"))
	scale := objc.Send[float64](main, objc.RegisterName("backingScaleFactor"))
	h := min(float64(m.Height)/max(scale, 1), vis.Size.H*0.9)
	w := h * float64(m.Width) / float64(m.Height)
	if w > vis.Size.W*0.9 {
		w = vis.Size.W * 0.9
		h = w * float64(m.Height) / float64(m.Width)
	}
	const style = 1 | 2 | 4 | 8 // titled, closable, miniaturizable, resizable
	win := objc.ID(objc.GetClass("NSWindow")).Send(selAlloc).Send(objc.RegisterName("initWithContentRect:styleMask:backing:defer:"),
		nsRect{Size: nsSize{W: w, H: h}}, style, 2, false)
	win.Send(objc.RegisterName("setTitle:"), nsString(title))
	win.Send(objc.RegisterName("setContentAspectRatio:"), nsSize{W: float64(m.Width), H: float64(m.Height)})
	win.Send(objc.RegisterName("setReleasedWhenClosed:"), false)

	vc, err := viewClass()
	if err != nil {
		return err
	}
	nv := objc.ID(vc).Send(selAlloc).Send(objc.RegisterName("initWithFrame:"), nsRect{Size: nsSize{W: w, H: h}})
	nv.Send(objc.RegisterName("setWantsLayer:"), true)
	nv.Send(objc.RegisterName("setLayerUsesCoreImageFilters:"), true)
	win.Send(objc.RegisterName("setContentView:"), nv)
	v.win, v.nv = win, nv
	layer := nv.Send(objc.RegisterName("layer"))
	v.layer = layer
	if g, err := purego.Dlsym(purego.RTLD_DEFAULT, "kCAGravityResize"); err == nil {
		layer.Send(objc.RegisterName("setContentsGravity:"), *(*objc.ID)(ptrOf(g)))
	}
	black := objc.ID(objc.GetClass("NSColor")).Send(objc.RegisterName("blackColor"))
	layer.Send(objc.RegisterName("setBackgroundColor:"), black.Send(objc.RegisterName("CGColor")))
	v.setFilter(false)
	v.swapped = 0

	win.Send(objc.RegisterName("center"))
	win.Send(objc.RegisterName("makeKeyAndOrderFront:"), objc.ID(0))
	win.Send(objc.RegisterName("makeFirstResponder:"), nv)
	app.Send(objc.RegisterName("activateIgnoringOtherApps:"), true)
	return nil
}

var (
	classOnce        sync.Once
	theViewClass     objc.Class
	theDelegateClass objc.Class
	classErr         error
)

func delegateClass() (objc.Class, error) {
	registerClasses()
	return theDelegateClass, classErr
}

func viewClass() (objc.Class, error) {
	registerClasses()
	return theViewClass, classErr
}

func registerClasses() {
	classOnce.Do(func() {
		yes := func(objc.ID, objc.SEL) bool { return true }
		theViewClass, classErr = objc.RegisterClass("BaconScreenView", objc.GetClass("NSView"), nil, nil, []objc.MethodDef{
			{Cmd: objc.RegisterName("acceptsFirstResponder"), Fn: yes},
			{Cmd: objc.RegisterName("isFlipped"), Fn: yes},
			{Cmd: objc.RegisterName("acceptsFirstMouse:"), Fn: func(objc.ID, objc.SEL, objc.ID) bool { return true }},
			{Cmd: objc.RegisterName("mouseDown:"), Fn: func(self objc.ID, _ objc.SEL, e objc.ID) { theView.mouse(self, e, TouchDown) }},
			{Cmd: objc.RegisterName("mouseDragged:"), Fn: func(self objc.ID, _ objc.SEL, e objc.ID) { theView.mouse(self, e, TouchMove) }},
			{Cmd: objc.RegisterName("mouseUp:"), Fn: func(self objc.ID, _ objc.SEL, e objc.ID) { theView.mouse(self, e, TouchUp) }},
			{Cmd: objc.RegisterName("keyDown:"), Fn: func(_ objc.ID, _ objc.SEL, e objc.ID) { theView.key(e, true) }},
			{Cmd: objc.RegisterName("keyUp:"), Fn: func(_ objc.ID, _ objc.SEL, e objc.ID) { theView.key(e, false) }},
			{Cmd: objc.RegisterName("flagsChanged:"), Fn: func(_ objc.ID, _ objc.SEL, e objc.ID) { theView.flagsChanged(e) }},
		})
		if classErr != nil {
			return
		}
		theDelegateClass, classErr = objc.RegisterClass("BaconScreenDelegate", objc.GetClass("NSObject"), nil, nil, []objc.MethodDef{
			{Cmd: objc.RegisterName("applicationShouldTerminateAfterLastWindowClosed:"), Fn: func(objc.ID, objc.SEL, objc.ID) bool { return true }},
		})
	})
}

// mouse sends a touch where the mouse is, in pixels of the screen.
func (v *view) mouse(self, e objc.ID, kind uint8) {
	p := objc.Send[nsPoint](e, selLocation)
	p = objc.Send[nsPoint](self, selConvertPoint, p, objc.ID(0))
	b := objc.Send[nsRect](self, selBounds)
	if b.Size.W <= 0 || b.Size.H <= 0 {
		return
	}
	x := int32(p.X * float64(v.mode.Width) / b.Size.W)
	y := int32(p.Y * float64(v.mode.Height) / b.Size.H)
	v.c.Input(Event{Kind: kind, X: x, Y: y})
}

func (v *view) key(e objc.ID, down bool) {
	if down && objc.Send[bool](e, selIsARepeat) {
		return // the guest repeats keys itself
	}
	code := uint16(objc.Send[uint64](e, selKeyCode))
	if lk := macKeys[code]; lk != 0 {
		kind := uint8(KeyUp)
		if down {
			kind = KeyDown
		}
		v.c.Input(Event{Kind: kind, Code: lk})
	}
}

// Modifier keys come as flagsChanged, with the mask they changed.
var modifierMasks = map[uint16]uint64{
	0x38: 1 << 17, 0x3c: 1 << 17, // shift
	0x3b: 1 << 18, 0x3e: 1 << 18, // control
	0x3a: 1 << 19, 0x3d: 1 << 19, // option
	0x37: 1 << 20, 0x36: 1 << 20, // command
	0x39: 1 << 16, // caps lock
}

func (v *view) flagsChanged(e objc.ID) {
	code := uint16(objc.Send[uint64](e, selKeyCode))
	flags := objc.Send[uint64](e, selModifierFlags)
	mask, ok := modifierMasks[code]
	lk := macKeys[code]
	if !ok || lk == 0 {
		return
	}
	kind := uint8(KeyUp)
	if flags&mask != 0 {
		kind = KeyDown
	}
	if code == 0x39 { // caps lock: one press each time it changes
		v.c.Input(Event{Kind: KeyDown, Code: lk}, Event{Kind: KeyUp, Code: lk})
		return
	}
	v.c.Input(Event{Kind: kind, Code: lk})
}

// macKeys maps macOS virtual key codes (kVK_*) to Linux's KEY_*.
var macKeys = map[uint16]uint16{
	0x00: 30, 0x01: 31, 0x02: 32, 0x03: 33, 0x04: 35, 0x05: 34, 0x06: 44, 0x07: 45, 0x08: 46, 0x09: 47,
	0x0b: 48, 0x0c: 16, 0x0d: 17, 0x0e: 18, 0x0f: 19, 0x10: 21, 0x11: 20, 0x12: 2, 0x13: 3, 0x14: 4,
	0x15: 5, 0x16: 7, 0x17: 6, 0x18: 13, 0x19: 10, 0x1a: 8, 0x1b: 12, 0x1c: 9, 0x1d: 11, 0x1e: 27,
	0x1f: 24, 0x20: 22, 0x21: 26, 0x22: 23, 0x23: 25, 0x24: 28, 0x25: 38, 0x26: 36, 0x27: 40, 0x28: 37,
	0x29: 39, 0x2a: 43, 0x2b: 51, 0x2c: 53, 0x2d: 49, 0x2e: 50, 0x2f: 52, 0x30: 15, 0x31: 57, 0x32: 41,
	0x33: 14, // delete: backspace
	0x35: 1,  // escape
	0x37: 125, 0x36: 126, 0x38: 42, 0x3c: 54, 0x39: 58, 0x3a: 56, 0x3d: 100, 0x3b: 29, 0x3e: 97,
	0x7a: 59, 0x78: 60, 0x63: 61, 0x76: 62, 0x60: 63, 0x61: 64, 0x62: 65, 0x64: 66, 0x65: 67, 0x6d: 68,
	0x67: 87, 0x6f: 88,
	0x75: 111, 0x73: 102, 0x77: 107, 0x74: 104, 0x79: 109, // forward delete, home, end, page up, page down
	0x7b: 105, 0x7c: 106, 0x7d: 108, 0x7e: 103, // arrows
	0x4c: 96, // keypad enter
}
