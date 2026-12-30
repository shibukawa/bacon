//go:build darwin && arm64

package screen

import (
	"errors"
	"math"
	"runtime"
	"strconv"
	"strings"
	"structs"
	"sync"
	"time"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// The viewer of macOS: a window whose view's layer has the frame's
// IOSurface as its contents, so that nothing is copied. A Core Image color
// matrix on the layer puts R and B in their place for RGBA buffers and
// makes the screen opaque (the X of XRGB is anything). The mouse is a
// finger on the touch panel; keys go to the keyboard, but for those with
// Command, which are the viewer's: the Device menu presses the hardware
// buttons and turns the device, as the SDK's emulator does (Cmd-P, Cmd-Up,
// Cmd-Left...). A turned device shows its screen turned in a window of the
// other aspect, and touches go where they are on the turned screen.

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
	o     Options
	mode  Mode
	rot   int     // how the device is turned (Rotation0...)
	layer objc.ID // the screen's: the view's layer has it, turned
	app   objc.ID
	win   objc.ID
	nv    objc.ID
	tools objc.ID // the toolbar: a window beside it, its child
	cur   uint32  // the buffer's ID, or 0

	ime    imeState   // the device's editor (ime_darwin.go)
	loc    Location   // where the device is
	maps   *mapServer // the map's page, once it was opened
	mapWin objc.ID
	gone   bool // the screen went: the viewer ends without OnClose

	mu       sync.Mutex
	surfaces map[uint32]Added
	todo     []any // for the main thread
	swapped  int   // -1 unknown, 0 BGRA, 1 RGBA: the filter on the layer
	flags    uint64

	dragging bool // the mouse's button is down: finger 0 is the mouse's
	pinch    struct {
		on    bool
		at    nsPoint // the pointer when it began
		scale float64
	}
	drag struct { // two fingers on the trackpad
		on bool
		at nsPoint
	}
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
func View(name, title string, o Options) error {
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

	v := &view{c: c, o: o, mode: c.Mode, rot: c.Rotation, loc: c.Location, surfaces: map[uint32]Added{}, swapped: -1}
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

// closing tells Options.OnClose the user closed the viewer (its window, or
// Quit), the window hidden first, as it may take a while.
func (v *view) closing() {
	if v.gone || v.o.OnClose == nil {
		return
	}
	v.win.Send(objc.RegisterName("orderOut:"), objc.ID(0))
	v.o.OnClose()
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
		case Rotated:
			v.turn(m.Rotation)
		case IMEMessage:
			v.imeMessage(m)
		case Located:
			v.loc = m.Location
			if v.maps != nil {
				v.maps.located(m.Location)
			}
		case Closed:
			v.gone = true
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
	d := objc.ID(delegate).Send(selAlloc).Send(selInit)
	app.Send(objc.RegisterName("setDelegate:"), d)

	// The Device menu: the hardware buttons and turning the device.
	devItem := objc.ID(objc.GetClass("NSMenuItem")).Send(selAlloc).Send(selInit)
	menubar.Send(objc.RegisterName("addItem:"), devItem)
	devMenu := objc.ID(objc.GetClass("NSMenu")).Send(selAlloc).Send(objc.RegisterName("initWithTitle:"), nsString("Device"))
	devMenu.Send(objc.RegisterName("setAutoenablesItems:"), false)
	for _, a := range deviceActions {
		if a.title == "" {
			devMenu.Send(objc.RegisterName("addItem:"), objc.ID(objc.GetClass("NSMenuItem")).Send(objc.RegisterName("separatorItem")))
			continue
		}
		it := objc.ID(objc.GetClass("NSMenuItem")).Send(selAlloc).Send(objc.RegisterName("initWithTitle:action:keyEquivalent:"),
			nsString(a.title), a.sel, nsString(a.key))
		if a.key != "" {
			it.Send(objc.RegisterName("setKeyEquivalentModifierMask:"), a.mods)
		}
		it.Send(objc.RegisterName("setTarget:"), d)
		devMenu.Send(objc.RegisterName("addItem:"), it)
	}
	devItem.Send(objc.RegisterName("setSubmenu:"), devMenu)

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
	if v.rot%2 == 1 {
		w, h = h, w
	}
	const style = 1 | 2 | 4 | 8 // titled, closable, miniaturizable, resizable
	win := objc.ID(objc.GetClass("NSWindow")).Send(selAlloc).Send(objc.RegisterName("initWithContentRect:styleMask:backing:defer:"),
		nsRect{Size: nsSize{W: w, H: h}}, style, 2, false)
	win.Send(objc.RegisterName("setTitle:"), nsString(title))
	win.Send(objc.RegisterName("setContentAspectRatio:"), v.aspect())
	win.Send(objc.RegisterName("setReleasedWhenClosed:"), false)
	win.Send(objc.RegisterName("setDelegate:"), d) // windowDidResize:

	vc, err := viewClass()
	if err != nil {
		return err
	}
	nv := objc.ID(vc).Send(selAlloc).Send(objc.RegisterName("initWithFrame:"), nsRect{Size: nsSize{W: w, H: h}})
	nv.Send(objc.RegisterName("setWantsLayer:"), true)
	nv.Send(objc.RegisterName("setLayerUsesCoreImageFilters:"), true)
	win.Send(objc.RegisterName("setContentView:"), nv)
	v.win, v.nv = win, nv
	// The screen is a layer of the view's layer, which it turns.
	back := nv.Send(objc.RegisterName("layer"))
	black := objc.ID(objc.GetClass("NSColor")).Send(objc.RegisterName("blackColor"))
	back.Send(objc.RegisterName("setBackgroundColor:"), black.Send(objc.RegisterName("CGColor")))
	layer := objc.ID(objc.GetClass("CALayer")).Send(objc.RegisterName("layer"))
	back.Send(objc.RegisterName("addSublayer:"), layer)
	v.layer = layer
	if g, err := purego.Dlsym(purego.RTLD_DEFAULT, "kCAGravityResize"); err == nil {
		layer.Send(objc.RegisterName("setContentsGravity:"), *(*objc.ID)(ptrOf(g)))
	}
	layer.Send(objc.RegisterName("setBackgroundColor:"), black.Send(objc.RegisterName("CGColor")))
	v.setFilter(false)
	v.swapped = 0
	v.layout()

	win.Send(objc.RegisterName("center"))
	win.Send(objc.RegisterName("makeKeyAndOrderFront:"), objc.ID(0))
	win.Send(objc.RegisterName("makeFirstResponder:"), nv)
	v.tools = makeToolbar(d)
	win.Send(objc.RegisterName("addChildWindow:ordered:"), v.tools, 1) // NSWindowAbove
	v.placeToolbar()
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
		var protocols []*objc.Protocol
		if p := objc.GetProtocol("NSTextInputClient"); p != nil {
			protocols = append(protocols, p) // macOS's input methods give it their text
		}
		theViewClass, classErr = objc.RegisterClass("BaconScreenView", objc.GetClass("NSView"), protocols, nil, append([]objc.MethodDef{
			{Cmd: objc.RegisterName("acceptsFirstResponder"), Fn: yes},
			{Cmd: objc.RegisterName("isFlipped"), Fn: yes},
			{Cmd: objc.RegisterName("acceptsFirstMouse:"), Fn: func(objc.ID, objc.SEL, objc.ID) bool { return true }},
			{Cmd: objc.RegisterName("mouseDown:"), Fn: func(self objc.ID, _ objc.SEL, e objc.ID) { theView.mouse(self, e, TouchDown) }},
			{Cmd: objc.RegisterName("mouseDragged:"), Fn: func(self objc.ID, _ objc.SEL, e objc.ID) { theView.mouse(self, e, TouchMove) }},
			{Cmd: objc.RegisterName("mouseUp:"), Fn: func(self objc.ID, _ objc.SEL, e objc.ID) { theView.mouse(self, e, TouchUp) }},
			{Cmd: objc.RegisterName("magnifyWithEvent:"), Fn: func(self objc.ID, _ objc.SEL, e objc.ID) { theView.magnify(self, e) }},
			{Cmd: objc.RegisterName("scrollWheel:"), Fn: func(self objc.ID, _ objc.SEL, e objc.ID) { theView.scroll(self, e) }},
			{Cmd: objc.RegisterName("swipeWithEvent:"), Fn: func(_ objc.ID, _ objc.SEL, e objc.ID) { theView.swipe(e) }},
			{Cmd: objc.RegisterName("otherMouseDown:"), Fn: func(_ objc.ID, _ objc.SEL, e objc.ID) { theView.otherMouse(e) }},
			{Cmd: objc.RegisterName("keyDown:"), Fn: func(_ objc.ID, _ objc.SEL, e objc.ID) { theView.key(e, true) }},
			{Cmd: objc.RegisterName("keyUp:"), Fn: func(_ objc.ID, _ objc.SEL, e objc.ID) { theView.key(e, false) }},
			{Cmd: objc.RegisterName("flagsChanged:"), Fn: func(_ objc.ID, _ objc.SEL, e objc.ID) { theView.flagsChanged(e) }},
		}, imeMethods()...))
		if classErr != nil {
			return
		}
		defs := []objc.MethodDef{
			{Cmd: objc.RegisterName("applicationShouldTerminateAfterLastWindowClosed:"), Fn: func(objc.ID, objc.SEL, objc.ID) bool { return true }},
			// terminate: exits and View does not return: OnClose runs here.
			{Cmd: objc.RegisterName("applicationShouldTerminate:"), Fn: func(objc.ID, objc.SEL, objc.ID) uint { theView.closing(); return 1 }}, // NSTerminateNow
			{Cmd: objc.RegisterName("windowDidResize:"), Fn: func(objc.ID, objc.SEL, objc.ID) { theView.layout(); theView.placeToolbar() }},
			{Cmd: objc.RegisterName("windowDidBecomeKey:"), Fn: func(objc.ID, objc.SEL, objc.ID) { theView.syncClipboard() }},
		}
		for _, a := range deviceActions {
			if a.title != "" {
				a := a
				defs = append(defs, objc.MethodDef{Cmd: a.sel, Fn: func(objc.ID, objc.SEL, objc.ID) { a.do(theView) }})
			}
		}
		theDelegateClass, classErr = objc.RegisterClass("BaconScreenDelegate", objc.GetClass("NSObject"), nil, nil, defs)
	})
}

// mouse sends a touch where the mouse is, in pixels of the screen: of the
// turned screen if the device is turned.
func (v *view) mouse(self, e objc.ID, kind uint8) {
	v.touch(self, kind, 0, v.at(self, e))
	v.dragging = kind != TouchUp
}

// at is where an event is in the view.
func (v *view) at(self, e objc.ID) nsPoint {
	return objc.Send[nsPoint](self, selConvertPoint, objc.Send[nsPoint](e, selLocation), objc.ID(0))
}

// touch sends a finger's touch at p, a point of the view (kept inside it).
func (v *view) touch(self objc.ID, kind, slot uint8, p nsPoint) {
	b := objc.Send[nsRect](self, selBounds)
	if b.Size.W <= 0 || b.Size.H <= 0 {
		return
	}
	u := min(max(p.X/b.Size.W, 0), 1)
	w := min(max(p.Y/b.Size.H, 0), 1)
	x, y := screenPoint(v.rot, u, w)
	v.c.Input(Event{Kind: kind, Slot: slot, X: int32(x * float64(v.mode.Width-1)), Y: int32(y * float64(v.mode.Height-1))})
}

// NSEvent's phases.
const (
	phaseBegan     = 1
	phaseChanged   = 4
	phaseEnded     = 8
	phaseCancelled = 16
)

var (
	selPhase         = objc.RegisterName("phase")
	selMomentumPhase = objc.RegisterName("momentumPhase")
)

// magnify turns a pinch of the trackpad into two fingers on the screen,
// on either side of the pointer, as far apart as the pinch says.
func (v *view) magnify(self, e objc.ID) {
	if v.dragging {
		return
	}
	const start = 120.0 // points between the fingers when a pinch begins
	phase := objc.Send[uint64](e, selPhase)
	m := objc.Send[float64](e, objc.RegisterName("magnification"))
	fingers := func(kind uint8) {
		d := start * v.pinch.scale / 2
		v.touch(self, kind, 0, nsPoint{X: v.pinch.at.X - d, Y: v.pinch.at.Y})
		v.touch(self, kind, 1, nsPoint{X: v.pinch.at.X + d, Y: v.pinch.at.Y})
	}
	switch {
	case phase&phaseBegan != 0:
		v.pinch.on, v.pinch.at, v.pinch.scale = true, v.at(self, e), 1
		fingers(TouchDown)
	case phase&phaseChanged != 0 && v.pinch.on:
		v.pinch.scale = min(max(v.pinch.scale*(1+m), 0.1), 8)
		fingers(TouchMove)
	case phase&(phaseEnded|phaseCancelled) != 0 && v.pinch.on:
		v.pinch.on = false
		fingers(TouchUp)
	}
}

// scroll turns two fingers on the trackpad into one on the screen that
// drags as they move (a fling when they leave fast; the trackpad's own
// momentum is left out), and a mouse's wheel into short swipes.
func (v *view) scroll(self, e objc.ID) {
	if v.dragging || v.pinch.on {
		return
	}
	dx := objc.Send[float64](e, objc.RegisterName("scrollingDeltaX"))
	dy := objc.Send[float64](e, objc.RegisterName("scrollingDeltaY"))
	if !objc.Send[bool](e, objc.RegisterName("hasPreciseScrollingDeltas")) {
		// A wheel's notch: a swipe of some 40 points per line.
		p := v.at(self, e)
		v.touch(self, TouchDown, 0, p)
		for i := 1; i <= 4; i++ {
			f := float64(i) / 4
			v.touch(self, TouchMove, 0, nsPoint{X: p.X + dx*40*f, Y: p.Y + dy*40*f})
		}
		v.touch(self, TouchUp, 0, nsPoint{X: p.X + dx*40, Y: p.Y + dy*40})
		return
	}
	if objc.Send[uint64](e, selMomentumPhase) != 0 {
		return
	}
	switch phase := objc.Send[uint64](e, selPhase); {
	case phase&phaseBegan != 0:
		v.drag.on, v.drag.at = true, v.at(self, e)
		v.touch(self, TouchDown, 0, v.drag.at)
	case phase&phaseChanged != 0 && v.drag.on:
		v.drag.at.X += dx
		v.drag.at.Y += dy
		v.touch(self, TouchMove, 0, v.drag.at)
	case phase&(phaseEnded|phaseCancelled) != 0 && v.drag.on:
		v.drag.on = false
		v.touch(self, TouchUp, 0, v.drag.at)
	}
}

// swipe is a swipe of three fingers (where the trackpad is set so): back
// or forward, as in a browser.
func (v *view) swipe(e objc.ID) {
	switch dx := objc.Send[float64](e, objc.RegisterName("deltaX")); {
	case dx > 0:
		v.press(KeyBack, 0)
	case dx < 0:
		v.press(KeyForward, 0)
	}
}

// otherMouse is a mouse's side buttons: back and forward.
func (v *view) otherMouse(e objc.ID) {
	switch objc.Send[int64](e, objc.RegisterName("buttonNumber")) {
	case 3:
		v.press(KeyBack, 0)
	case 4:
		v.press(KeyForward, 0)
	}
}

// aspect is the window's: the screen's, turned.
func (v *view) aspect() nsSize {
	w, h := float64(v.mode.Width), float64(v.mode.Height)
	if v.rot%2 == 1 {
		w, h = h, w
	}
	return nsSize{W: w, H: h}
}

// layout puts the screen's layer in the middle of the view, turned.
func (v *view) layout() {
	if v == nil || v.nv == 0 || v.layer == 0 {
		return
	}
	b := objc.Send[nsRect](v.nv, selBounds)
	w, h := b.Size.W, b.Size.H
	if v.rot%2 == 1 {
		w, h = h, w
	}
	ca := objc.ID(objc.GetClass("CATransaction"))
	ca.Send(objc.RegisterName("begin"))
	ca.Send(objc.RegisterName("setDisableActions:"), true)
	v.layer.Send(objc.RegisterName("setBounds:"), nsRect{Size: nsSize{W: w, H: h}})
	v.layer.Send(objc.RegisterName("setPosition:"), nsPoint{X: b.Size.W / 2, Y: b.Size.H / 2})
	// A quarter turn counterclockwise is +pi/2 where y goes up, -pi/2 in
	// a flipped layer (y down, as the view is).
	angle := float64(v.rot) * math.Pi / 2
	if objc.Send[bool](v.layer.Send(objc.RegisterName("superlayer")), objc.RegisterName("isGeometryFlipped")) {
		angle = -angle
	}
	num := objc.ID(objc.GetClass("NSNumber")).Send(objc.RegisterName("numberWithDouble:"), angle)
	v.layer.Send(objc.RegisterName("setValue:forKeyPath:"), num, nsString("transform.rotation.z"))
	ca.Send(objc.RegisterName("commit"))
}

// turn shows the device turned so: the window takes the other aspect if
// that changes, keeping its size.
func (v *view) turn(rot int) {
	rot &= 3
	if rot == v.rot {
		return
	}
	swap := (rot-v.rot)%2 != 0
	v.rot = rot
	v.win.Send(objc.RegisterName("setContentAspectRatio:"), v.aspect())
	if swap {
		b := objc.Send[nsRect](v.nv, selBounds)
		v.win.Send(objc.RegisterName("setContentSize:"), nsSize{W: b.Size.H, H: b.Size.W})
	}
	v.layout()
}

// press presses a hardware key and lets it go, after hold.
func (v *view) press(code uint16, hold time.Duration) {
	v.c.Input(Event{Kind: KeyDown, Code: code})
	if hold == 0 {
		v.c.Input(Event{Kind: KeyUp, Code: code})
		return
	}
	time.AfterFunc(hold, func() { v.c.Input(Event{Kind: KeyUp, Code: code}) })
}

// shutdown ends the device at once, as pulling its battery, if the user
// says so.
func (v *view) shutdown() {
	if v.o.OnShutdown == nil {
		return
	}
	a := objc.ID(objc.GetClass("NSAlert")).Send(selAlloc).Send(selInit)
	a.Send(objc.RegisterName("setMessageText:"), nsString("Shut down the device now?"))
	a.Send(objc.RegisterName("setInformativeText:"), nsString("It stops at once, as when its battery is pulled: what its apps have not saved is lost."))
	a.Send(objc.RegisterName("setAlertStyle:"), 2) // critical
	a.Send(objc.RegisterName("addButtonWithTitle:"), nsString("Shut Down"))
	a.Send(objc.RegisterName("addButtonWithTitle:"), nsString("Cancel"))
	if objc.Send[int64](a, objc.RegisterName("runModal")) == 1000 { // the first button
		go v.o.OnShutdown()
	}
}

// openMap shows the map of where the device is (locmap.go), in a window of
// its own with a web view; again, it comes to the front.
func (v *view) openMap() {
	if v.mapWin != 0 {
		v.mapWin.Send(objc.RegisterName("makeKeyAndOrderFront:"), objc.ID(0))
		return
	}
	if _, err := purego.Dlopen("/System/Library/Frameworks/WebKit.framework/WebKit", purego.RTLD_NOW|purego.RTLD_GLOBAL); err != nil {
		return
	}
	if v.maps == nil {
		m, err := startMap(v.loc, v.c.SetLocation)
		if err != nil {
			return
		}
		v.maps = m
	}
	const style = 1 | 2 | 4 | 8 // titled, closable, miniaturizable, resizable
	frame := nsRect{Size: nsSize{W: 720, H: 560}}
	win := objc.ID(objc.GetClass("NSWindow")).Send(selAlloc).Send(objc.RegisterName("initWithContentRect:styleMask:backing:defer:"),
		frame, style, 2, false)
	win.Send(objc.RegisterName("setTitle:"), nsString("Location"))
	win.Send(objc.RegisterName("setReleasedWhenClosed:"), false)
	conf := objc.ID(objc.GetClass("WKWebViewConfiguration")).Send(objc.RegisterName("new"))
	web := objc.ID(objc.GetClass("WKWebView")).Send(selAlloc).Send(objc.RegisterName("initWithFrame:configuration:"), frame, conf)
	web.Send(objc.RegisterName("setAutoresizingMask:"), uint64(2|16)) // width and height sizable
	u := objc.ID(objc.GetClass("NSURL")).Send(objc.RegisterName("URLWithString:"), nsString(v.maps.URL))
	web.Send(objc.RegisterName("loadRequest:"), objc.ID(objc.GetClass("NSURLRequest")).Send(objc.RegisterName("requestWithURL:"), u))
	win.Send(objc.RegisterName("setContentView:"), web)
	win.Send(objc.RegisterName("center"))
	win.Send(objc.RegisterName("makeKeyAndOrderFront:"), objc.ID(0))
	v.mapWin = win
}

// rotate turns the device a quarter left (+1) or right (-1).
func (v *view) rotate(by int) {
	r := (v.rot + by + 4) % 4
	if v.o.OnRotate != nil {
		go v.o.OnRotate(r)
	}
	v.c.Rotate(r) // the screen tells the viewers, this one too (turn)
}

// The toolbar beside the window, as the SDK's emulator has: a button for
// each hardware key and for turning the device (deviceActions, by title),
// with the SF Symbol it shows (a title where the symbol is missing).
var toolbarItems = []struct{ action, symbol, short string }{
	{"Power", "power", "Pwr"},
	{"Volume Up", "speaker.plus.fill", "Vol+"},
	{"Volume Down", "speaker.minus.fill", "Vol-"},
	{"Rotate Left", "rotate.left", "RotL"},
	{"Rotate Right", "rotate.right", "RotR"},
	{"Back", "arrowtriangle.backward.fill", "Back"},
	{"Home", "circle.fill", "Home"},
	{"Overview", "square.fill", "Apps"},
	{"Location…", "location.fill", "GPS"},
	{"Shut Down…", "xmark.octagon.fill", "Off"},
}

const (
	toolButton = 36.0 // points
	toolPad    = 6.0
	toolGap    = 8.0 // from the window
)

// makeToolbar makes the toolbar's window: borderless, rounded, that does
// not take the keyboard from the screen's window when clicked.
func makeToolbar(target objc.ID) objc.ID {
	n := float64(len(toolbarItems))
	w, h := toolButton+2*toolPad, n*(toolButton+toolPad)+toolPad
	const borderless, nonactivating = 0, 1 << 7
	p := objc.ID(objc.GetClass("NSPanel")).Send(selAlloc).Send(objc.RegisterName("initWithContentRect:styleMask:backing:defer:"),
		nsRect{Size: nsSize{W: w, H: h}}, borderless|nonactivating, 2, false)
	p.Send(objc.RegisterName("setReleasedWhenClosed:"), false)
	p.Send(objc.RegisterName("setBecomesKeyOnlyIfNeeded:"), true)
	p.Send(objc.RegisterName("setOpaque:"), false)
	p.Send(objc.RegisterName("setHasShadow:"), true)
	clear := objc.ID(objc.GetClass("NSColor")).Send(objc.RegisterName("clearColor"))
	p.Send(objc.RegisterName("setBackgroundColor:"), clear)
	content := p.Send(objc.RegisterName("contentView"))
	content.Send(objc.RegisterName("setWantsLayer:"), true)
	bg := objc.ID(objc.GetClass("NSColor")).Send(objc.RegisterName("windowBackgroundColor"))
	content.Send(objc.RegisterName("layer")).Send(objc.RegisterName("setBackgroundColor:"), bg.Send(objc.RegisterName("CGColor")))
	content.Send(objc.RegisterName("layer")).Send(objc.RegisterName("setCornerRadius:"), 10.0)
	for i, it := range toolbarItems {
		var act *deviceAction
		for j := range deviceActions {
			if deviceActions[j].title == it.action {
				act = &deviceActions[j]
			}
		}
		if act == nil {
			continue
		}
		img := objc.ID(objc.GetClass("NSImage")).Send(objc.RegisterName("imageWithSystemSymbolName:accessibilityDescription:"),
			nsString(it.symbol), nsString(it.action))
		if img != 0 {
			// Larger than the default, for buttons of a toolbar.
			cfg := objc.ID(objc.GetClass("NSImageSymbolConfiguration")).Send(objc.RegisterName("configurationWithPointSize:weight:"), 18.0, 0.0)
			if cfg != 0 {
				if big := img.Send(objc.RegisterName("imageWithSymbolConfiguration:"), cfg); big != 0 {
					img = big
				}
			}
		}
		var b objc.ID
		if img != 0 {
			b = objc.ID(objc.GetClass("NSButton")).Send(objc.RegisterName("buttonWithImage:target:action:"), img, target, act.sel)
		} else {
			b = objc.ID(objc.GetClass("NSButton")).Send(objc.RegisterName("buttonWithTitle:target:action:"), nsString(it.short), target, act.sel)
		}
		b.Send(objc.RegisterName("setBordered:"), false)
		b.Send(objc.RegisterName("setToolTip:"), nsString(act.title+shortcutText(act)))
		y := h - toolPad - float64(i+1)*(toolButton+toolPad) + toolPad // from the top (the view is not flipped)
		b.Send(objc.RegisterName("setFrame:"), nsRect{Origin: nsPoint{X: toolPad, Y: y}, Size: nsSize{W: toolButton, H: toolButton}})
		content.Send(objc.RegisterName("addSubview:"), b)
	}
	return p
}

// shortcutText is the key equivalent of an action as a tooltip says it.
func shortcutText(a *deviceAction) string {
	if a.key == "" {
		return ""
	}
	s := " ("
	if a.mods&(1<<17) != 0 {
		s += "⇧"
	}
	s += "⌘"
	switch a.key {
	case "\uf700":
		s += "↑"
	case "\uf701":
		s += "↓"
	case "\uf702":
		s += "←"
	case "\uf703":
		s += "→"
	case "\x08":
		s += "⌫"
	default:
		s += strings.ToUpper(a.key)
	}
	return s + ")"
}

// placeToolbar puts the toolbar to the right of the window, its top at
// the top of the screen's view.
func (v *view) placeToolbar() {
	if v == nil || v.tools == 0 || v.win == 0 {
		return
	}
	f := objc.Send[nsRect](v.win, objc.RegisterName("frame"))
	c := objc.Send[nsRect](v.win, objc.RegisterName("contentRectForFrameRect:"), f)
	tf := objc.Send[nsRect](v.tools, objc.RegisterName("frame"))
	top := c.Origin.Y + c.Size.H
	v.tools.Send(objc.RegisterName("setFrameOrigin:"), nsPoint{X: f.Origin.X + f.Size.W + toolGap, Y: top - tf.Size.H})
}

// deviceActions are the Device menu's items: title, key equivalent with
// its modifiers, and what they do (none: a separator).
var deviceActions = func() []deviceAction {
	const cmd, shift = 1 << 20, 1 << 17
	key := func(code uint16, hold time.Duration) func(*view) {
		return func(v *view) { v.press(code, hold) }
	}
	acts := []deviceAction{
		{title: "Power", key: "p", mods: cmd, do: key(KeyPower, 0)},
		{title: "Power (Long Press)", do: key(KeyPower, 1500*time.Millisecond)},
		{title: "Volume Up", key: "\uf700", mods: cmd, do: key(KeyVolumeUp, 0)},
		{title: "Volume Down", key: "\uf701", mods: cmd, do: key(KeyVolumeDown, 0)},
		{},
		{title: "Back", key: "\x08", mods: cmd, do: key(KeyBack, 0)},
		{title: "Home", key: "h", mods: cmd | shift, do: key(KeyHome, 0)},
		{title: "Overview", key: "o", mods: cmd, do: key(KeyAppSelect, 0)},
		{},
		{title: "Rotate Left", key: "\uf702", mods: cmd, do: func(v *view) { v.rotate(1) }},
		{title: "Rotate Right", key: "\uf703", mods: cmd, do: func(v *view) { v.rotate(-1) }},
		{},
		{title: "Location…", key: "l", mods: cmd, do: func(v *view) { v.openMap() }},
		{},
		{title: "Shut Down…", do: func(v *view) { v.shutdown() }},
	}
	for i := range acts {
		if acts[i].title != "" {
			acts[i].sel = objc.RegisterName("baconDevice" + strconv.Itoa(i) + ":")
		}
	}
	return acts
}()

type deviceAction struct {
	title, key string
	mods       uint64
	do         func(*view)
	sel        objc.SEL
}

func (v *view) key(e objc.ID, down bool) {
	if down && objc.Send[bool](e, selIsARepeat) {
		return // the guest repeats keys itself
	}
	code := uint16(objc.Send[uint64](e, selKeyCode))
	if objc.Send[uint64](e, selModifierFlags)&(1<<20) != 0 {
		// With Command: the viewer's (its menu took those it has), but for
		// the Mac's editing keys, which are Control's on Android.
		if lk, ok := commandKeys[code]; ok && down {
			if code == 0x09 { // Cmd-V: the Mac's clipboard first
				v.syncClipboard()
			}
			v.c.Input(Event{Kind: KeyDown, Code: keyLeftCtrl}, Event{Kind: KeyDown, Code: lk},
				Event{Kind: KeyUp, Code: lk}, Event{Kind: KeyUp, Code: keyLeftCtrl})
		}
		return
	}
	if v.imeKey(e, down, code) {
		return // macOS's input method took it: text for the device's editor
	}
	if lk := macKeys[code]; lk != 0 {
		kind := uint8(KeyUp)
		if down {
			kind = KeyDown
		}
		v.c.Input(Event{Kind: kind, Code: lk})
	}
}

// keyLeftCtrl is Linux's KEY_LEFTCTRL.
const keyLeftCtrl = 29

// commandKeys are the Mac's editing keys with Command (Cmd-A, -Z, -X, -C,
// -V; with Shift too, which Android has as it is), which the device gets
// with Control: kVK_* to Linux's KEY_*.
var commandKeys = map[uint16]uint16{0x00: 30, 0x06: 44, 0x07: 45, 0x08: 46, 0x09: 47}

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
	0x33: 14,                                                              // delete: backspace
	0x35: 1,                                                               // escape
	0x38: 42, 0x3c: 54, 0x39: 58, 0x3a: 56, 0x3d: 100, 0x3b: 29, 0x3e: 97, // not Command: the viewer's
	0x7a: 59, 0x78: 60, 0x63: 61, 0x76: 62, 0x60: 63, 0x61: 64, 0x62: 65, 0x64: 66, 0x65: 67, 0x6d: 68,
	0x67: 87, 0x6f: 88,
	0x75: 111, 0x73: 102, 0x77: 107, 0x74: 104, 0x79: 109, // forward delete, home, end, page up, page down
	0x7b: 105, 0x7c: 106, 0x7d: 108, 0x7e: 103, // arrows
	0x4c: 96, // keypad enter
}
