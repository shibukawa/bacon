//go:build linux && (amd64 || arm64)

package screen

import (
	"fmt"
	"image"
	"math"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"
)

// The viewer of Linux: an X window (Xwayland on Wayland) that Vulkan draws
// (vk_linux.go). The screen takes the window but for the toolbar on its
// right, at its aspect, turned as the device is; touches go where they are
// on the turned screen. The mouse is a finger; the touchpad's two fingers
// that scroll are one that drags, a wheel's notch a short swipe, and a
// pinch (XInput 2.4), or Ctrl with the wheel, two fingers that move apart or
// together. Touch screens have their fingers. Keys go to the keyboard but
// for those with Ctrl+Shift, which are the toolbar's buttons', and those
// that the computer's input method takes while the device has an editor
// (ime_linux.go).

type viewBuf struct {
	a    Added
	host uintptr
	size uint64
	imp  *hostBuf // imported, nil if not
}

type view struct {
	c     *Client
	o     Options
	x     *xcb
	win   uint32
	r     *renderer
	mode  Mode
	rot   int
	scale float64
	lay   layout
	ui    uiState

	msgs     chan any
	wakeMu   sync.Mutex
	wake     int           // eventfd: msgs has some (-1 once closed)
	quit     chan struct{} // the loop ended: nothing reads msgs
	received chan struct{} // receive ended
	done     bool
	err      error

	bufs     map[uint32]*viewBuf
	cur      *Show // what the texture has, nil for black
	pending  *Show // to put on the window, then to say so
	needDraw bool
	uiDirty  bool
	hoverAt  time.Time

	mouseDown bool // finger 0 is the mouse's
	toolKey   uint16
	drag      struct { // scrolling: finger 0 drags
		on     bool
		x, y   float64
		tx, ty float64   // where it glides to (a wheel's notches), a step a frame
		step   float64   // how far a step goes
		next   time.Time // the next step
		last   time.Time
	}
	pinch struct { // fingers 0 and 1
		on, wheel bool
		x, y      float64
		scale     float64
		last      time.Time
	}
	swipeDX float64
	touches map[uint32]uint8 // touch screens: XInput's touch IDs to fingers

	scrolls map[uint16]map[uint16]scrollClass
	lastVal map[[2]uint16]float64 // scroll valuators, by device and number

	aspect [2]int // the window's aspect that the window manager was told

	loc  Location   // where the device is
	maps *mapServer // its map, once opened

	keys map[uint8]bool   // the guest's keys that are down, by X key code
	held map[uint8]uint16 // hardware keys of shortcuts that are down

	ime imeState // the device's editor, IBus, the clipboard (ime_linux.go)
}

var testHook func(v *view) // started with the window (tests)

// View shows the screen of name in a window until the window is closed or
// the screen goes.
func View(name, title string, o Options) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	c, err := Dial(name)
	if err != nil {
		return err
	}
	x, err := openX()
	if err != nil {
		c.Close()
		return err
	}
	defer x.close()
	v := &view{c: c, o: o, x: x, mode: c.Mode, rot: c.Rotation, loc: c.Location, bufs: map[uint32]*viewBuf{}, msgs: make(chan any, 64),
		quit: make(chan struct{}), received: make(chan struct{}), touches: map[uint32]uint8{}, lastVal: map[[2]uint16]float64{}, keys: map[uint8]bool{}, held: map[uint8]uint16{}}
	v.ui.hover, v.ui.pressed, v.ui.dialogHover, v.ui.dialogPressed = -1, -1, -1, -1
	defer func() {
		if v.maps != nil {
			v.maps.close()
		}
	}()
	if v.mode.Width <= 0 || v.mode.Height <= 0 {
		return fmt.Errorf("screen: no mode")
	}
	v.scale = x.dpiScale()
	v.scrolls = x.scrollClasses()
	w, h := v.initialSize()
	v.win = x.createWindow(title, w, h, px(toolWidth+120, v.scale), toolbarHeight(v.scale))
	v.setHints(h)
	defer x.destroyWindow(x.conn, v.win)
	v.relayout(w, h)
	v.startIME()
	defer v.stopIME()
	if v.r, err = newRenderer(x.conn, v.win); err != nil {
		return err
	}
	defer v.r.destroy()
	defer v.freeBuffers()
	if os.Getenv("BACON_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "bacon: viewer on %s (import of host memory: %v, of dma-bufs: %v), XInput 2.%d\n", v.r.name, v.r.hostImport, v.r.dmabufImport, x.xiMinor)
	}
	efd, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		c.Close()
		return err
	}
	v.wake = efd
	go v.receive()
	if testHook != nil {
		go testHook(v)
	}
	v.loop()
	// receive ends with the connection, before its eventfd goes.
	close(v.quit)
	c.Close()
	<-v.received
	v.wakeMu.Lock()
	unix.Close(efd)
	v.wake = -1
	v.wakeMu.Unlock()
	return v.err
}

// initialSize is the window's: the screen at most 1:1, and within most of
// the display.
func (v *view) initialSize() (int, int) {
	sw, sh := float64(v.mode.Width), float64(v.mode.Height)
	if v.rot%2 == 1 {
		sw, sh = sh, sw
	}
	tw := float64(px(toolWidth, v.scale))
	availW, availH := float64(v.x.rootW)*0.9-tw, float64(v.x.rootH)*0.85
	h := min(sh, availH)
	w := h * sw / sh
	if w > availW {
		w = availW
		h = w * sh / sw
	}
	return windowSize(int(w), int(h), v.scale)
}

func (v *view) relayout(w, h int) {
	v.lay = makeLayout(w, h, v.scale, v.mode, v.rot)
	v.uiDirty, v.needDraw = true, true
}

// receive takes what the screen sends to the loop.
func (v *view) receive() {
	defer close(v.received)
	for {
		m := v.c.Next()
		if !v.post(m) {
			return
		}
		if _, ok := m.(Closed); ok {
			return
		}
	}
}

// post gives m to the loop; false if the loop ended.
func (v *view) post(m any) bool {
	select {
	case v.msgs <- m:
	case <-v.quit:
		return false
	}
	v.wakeMu.Lock()
	if v.wake >= 0 {
		unix.Write(v.wake, []byte{1, 0, 0, 0, 0, 0, 0, 0})
	}
	v.wakeMu.Unlock()
	return true
}

// do runs f in the loop (tests).
func (v *view) do(f func()) { v.post(f) }

func (v *view) loop() {
	xfd := int(v.x.fileDesc(v.x.conn))
	for !v.done {
		busy := v.events()
		v.messages()
		v.timers(time.Now())
		if v.done {
			break
		}
		if v.needDraw {
			v.render()
			busy = true
		}
		if busy {
			continue
		}
		if v.x.hasError(v.x.conn) != 0 {
			v.err = fmt.Errorf("screen: the X connection broke")
			return
		}
		timeout := -1
		if d, ok := v.nextTimer(time.Now()); ok {
			timeout = max(int(d/time.Millisecond)+1, 1)
		}
		fds := []unix.PollFd{{Fd: int32(xfd), Events: unix.POLLIN}, {Fd: int32(v.wake), Events: unix.POLLIN}}
		unix.Poll(fds, timeout)
		var b [8]byte
		unix.Read(v.wake, b[:])
	}
}

// messages handles what the screen sent.
func (v *view) messages() {
	for {
		select {
		case m := <-v.msgs:
			v.message(m)
		default:
			return
		}
	}
}

func (v *view) message(m any) {
	switch m := m.(type) {
	case Added:
		b := &viewBuf{a: m}
		b.host, b.size = Memory(m.Surface)
		if b.host != 0 {
			if isDmabuf(int(m.Surface)) {
				b.imp = v.r.importDmabuf(int(m.Surface), b.size)
			}
			if b.imp == nil {
				b.imp = v.r.importBuffer(b.host, b.size)
			}
		}
		v.bufs[m.ID] = b
	case Forget:
		if b, ok := v.bufs[m.ID]; ok {
			if v.cur != nil && v.cur.ID == m.ID {
				v.cur = nil // the texture keeps a copy; black, as on macOS
				v.needDraw = true
			}
			if b.imp != nil {
				v.r.freeBuffer(b.imp)
			}
			Release(b.a.Surface)
			delete(v.bufs, m.ID)
		}
	case Show:
		v.pending = &m // a newer one replaces one not drawn yet: Shown says both are
		v.needDraw = true
	case Rotated:
		v.turn(m.Rotation)
	case Located:
		v.loc = m.Location
		if v.maps != nil {
			v.maps.located(m.Location)
		}
		v.imeCursor()
	case IMEMessage:
		v.imeMessage(m)
	case *dbus.Signal:
		v.ibusSignal(m)
	case func():
		m()
	case Closed:
		v.done = true
	}
}

func (v *view) freeBuffers() {
	for id, b := range v.bufs {
		if b.imp != nil {
			v.r.freeBuffer(b.imp)
		}
		Release(b.a.Surface)
		delete(v.bufs, id)
	}
}

// render draws the window, with the new frame if there is one, and says
// that the frame is shown once the GPU has read its buffer.
func (v *view) render() {
	v.needDraw = false
	var up *upload
	if p := v.pending; p != nil {
		v.cur = nil
		if b, ok := v.bufs[p.ID]; ok && p.ID != 0 && b.host != 0 && frameFits(p, b.size) {
			span := uint64(p.Pitch)*uint64(p.Height-1) + 4*uint64(p.Width)
			up = &upload{rowLength: p.Pitch / 4, w: p.Width, h: p.Height}
			if b.imp != nil {
				up.buf, up.offset = b.imp, uint64(p.Offset)
			} else if sb, err := v.r.stage(b.host+uintptr(p.Offset), span); err == nil {
				up.buf = sb
			} else {
				up = nil
			}
			if up != nil {
				v.cur = p
			}
		}
	}
	var ui []byte
	if v.uiDirty {
		ui = paint(&v.lay, &v.ui).Pix
		v.uiDirty = false
	}
	var q *quad
	if v.cur != nil {
		q = v.screenQuad(v.cur.Format)
	}
	_, err := v.r.draw(uint32(v.lay.w), uint32(v.lay.h), up, ui, uint32(v.lay.w), uint32(v.lay.h), q, true)
	if err != nil {
		v.err, v.done = err, true
	}
	if p := v.pending; p != nil {
		v.pending = nil
		v.c.Shown(p.Seq)
	}
}

// frameFits reports whether the frame is inside a buffer of size bytes.
func frameFits(s *Show, size uint64) bool {
	if s.Width == 0 || s.Height == 0 || s.Pitch%4 != 0 || s.Offset%4 != 0 || s.Pitch < 4*s.Width {
		return false
	}
	switch s.Format {
	case XRGB8888, ARGB8888, XBGR8888, ABGR8888:
	default:
		return false
	}
	return uint64(s.Offset)+uint64(s.Pitch)*uint64(s.Height-1)+4*uint64(s.Width) <= size
}

// screenQuad is where the screen goes: its corners are those of the turned
// screen.
func (v *view) screenQuad(format uint32) *quad {
	s := v.lay.screen
	w, h := float32(v.lay.w), float32(v.lay.h)
	q := &quad{rect: [4]float32{2*float32(s.Min.X)/w - 1, 2*float32(s.Min.Y)/h - 1, 2*float32(s.Max.X)/w - 1, 2*float32(s.Max.Y)/h - 1}}
	for i := range 4 {
		x, y := screenPoint(v.rot, float64(i&1), float64(i>>1))
		q.uv[2*i], q.uv[2*i+1] = float32(x), float32(y)
	}
	if format == XRGB8888 || format == ARGB8888 {
		q.flags[0] = 1 // B, G, R in memory: the texture's R is B
	}
	q.flags[1] = 1
	return q
}

// turn shows the device turned so: the window takes the other aspect if
// that changes, keeping the screen's size.
func (v *view) turn(rot int) {
	rot &= 3
	if rot == v.rot {
		return
	}
	swap := (rot-v.rot)%2 != 0
	v.rot = rot
	if swap {
		w, h := windowSize(v.lay.screen.Dy(), v.lay.screen.Dx(), v.scale)
		v.x.resize(v.win, w, h)
		// Until the window is that size, the screen fits in the one it is.
	}
	v.setHints(v.lay.screen.Dx()) // the screen's height turned
	v.relayout(v.lay.w, v.lay.h)
}

// setHints tells the window manager the window's smallest size and its
// aspect at height h: the screen's, turned, beside the toolbar. Mutter
// applies an aspect to the whole window, without the base size that ICCCM
// subtracts first, and the toolbar's width does not grow with the window: so
// the aspect is that of the window of height h, told again as it changes.
func (v *view) setHints(h int) {
	sw, sh := v.mode.Width, v.mode.Height
	if v.rot%2 == 1 {
		sw, sh = sh, sw
	}
	tw := px(toolWidth, v.scale)
	h = max(h, 1)
	w := int(math.Round(float64(h)*float64(sw)/float64(sh))) + tw
	if [2]int{w, h} == v.aspect {
		return
	}
	v.aspect = [2]int{w, h}
	v.x.setSizeHints(v.win, px(toolWidth+120, v.scale), toolbarHeight(v.scale), w, h, tw)
}

// rotate turns the device a quarter left (+1) or right (-1).
func (v *view) rotate(by int) {
	r := (v.rot + by + 4) % 4
	if v.o.OnRotate != nil {
		go v.o.OnRotate(r)
	}
	v.c.Rotate(r) // the screen tells the viewers, this one too (turn)
}

// press presses a hardware key and lets it go.
func (v *view) press(code uint16) {
	v.c.Input(Event{Kind: KeyDown, Code: code}, Event{Kind: KeyUp, Code: code})
}

func (v *view) askShutdown() {
	if v.o.OnShutdown == nil {
		return
	}
	v.showDialog(shutdownDialog)
}

// showDialog puts d over the window; the buttons answer it (answer).
func (v *view) showDialog(d dialogBox) {
	v.ui.dialog, v.ui.dlg, v.ui.dialogHover, v.ui.dialogPressed = true, d, -1, -1
	v.uiDirty, v.needDraw = true, true
	v.releaseAll()
}

// answer closes the dialog with its button i.
func (v *view) answer(i int) {
	v.ui.dialog = false
	v.uiDirty, v.needDraw = true, true
	if v.ui.dlg.title == shutdownDialog.title && i == 1 {
		go v.o.OnShutdown()
	}
}

// showDevices says what the device has of the host's devices.
func (v *view) showDevices() {
	text := v.c.Devices
	if len(text) == 0 {
		text = []string{"The device does not say (its bacon is older than this viewer)."}
	}
	v.showDialog(dialogBox{title: "Devices", text: text, buttons: []string{"OK"}, red: -1})
}

// openMap opens the map of where the device is (locmap.go) in the user's
// browser, where it is set.
func (v *view) openMap() {
	if v.maps == nil {
		m, err := startMap(v.loc, v.c.SetLocation)
		if err != nil {
			fmt.Fprintln(os.Stderr, "bacon: the map:", err)
			return
		}
		v.maps = m
	}
	if err := exec.Command("xdg-open", v.maps.URL).Start(); err != nil {
		fmt.Fprintf(os.Stderr, "bacon: open the map of the device's location at %s (xdg-open: %v)\n", v.maps.URL, err)
	}
}

// touch sends a finger's touch at x, y of the window (kept on the screen).
func (v *view) touch(kind, slot uint8, x, y float64) {
	s := v.lay.screen
	if s.Dx() <= 0 || s.Dy() <= 0 {
		return
	}
	u := min(max((x-float64(s.Min.X))/float64(s.Dx()), 0), 1)
	w := min(max((y-float64(s.Min.Y))/float64(s.Dy()), 0), 1)
	sx, sy := screenPoint(v.rot, u, w)
	v.c.Input(Event{Kind: kind, Slot: slot, X: int32(math.Round(sx * float64(v.mode.Width-1))), Y: int32(math.Round(sy * float64(v.mode.Height-1)))})
}

func (v *view) onScreen(x, y float64) bool {
	return image.Pt(int(x), int(y)).In(v.lay.screen)
}

// button is a button of the mouse, pressed or let go at x, y.
func (v *view) button(b int, down bool, x, y float64, state uint32) {
	p := image.Pt(int(x), int(y))
	v.syncModifiers(state, 0)
	switch b {
	case 1:
	case 4, 5, 6, 7: // a wheel without smooth scrolling
		if down {
			d := wheelButtons[b]
			v.scroll(d[0], d[1], x, y, state&xControl != 0, true)
		}
		return
	case 8, 9: // the side buttons
		if down && !v.ui.dialog {
			v.press(map[int]uint16{8: KeyBack, 9: KeyForward}[b])
		}
		return
	default:
		return
	}
	if v.ui.dialog {
		_, _, bs := dialogRects(&v.lay, &v.ui.dlg)
		hit := -1
		for i, r := range bs {
			if p.In(r) {
				hit = i
			}
		}
		if down {
			v.ui.dialogPressed = hit
		} else {
			if hit >= 0 && hit == v.ui.dialogPressed {
				v.answer(hit)
			}
			v.ui.dialogPressed = -1
		}
		v.uiDirty, v.needDraw = true, true
		return
	}
	if down {
		if i := v.lay.button(p); i >= 0 {
			v.ui.pressed, v.ui.tip = i, false
			v.uiDirty, v.needDraw = true, true
			if k := toolbarItems[i].key; k != 0 {
				// Held for as long as the button is: a long press is one.
				v.c.Input(Event{Kind: KeyDown, Code: k})
				v.toolKey = k
			}
			return
		}
		if v.onScreen(x, y) && !v.pinch.on {
			v.endDrag()
			v.mouseDown = true
			v.touch(TouchDown, 0, x, y)
		}
		return
	}
	if i := v.ui.pressed; i >= 0 {
		v.ui.pressed = -1
		v.uiDirty, v.needDraw = true, true
		if v.toolKey != 0 {
			v.c.Input(Event{Kind: KeyUp, Code: v.toolKey})
			v.toolKey = 0
		} else if v.lay.button(p) == i && toolbarItems[i].do != nil {
			toolbarItems[i].do(v)
		}
	}
	if v.mouseDown {
		v.mouseDown = false
		v.touch(TouchUp, 0, x, y)
	}
}

// wheelButtons are the notches of buttons 4 to 7: up, down, left, right.
var wheelButtons = map[int][2]float64{4: {0, -1}, 5: {0, 1}, 6: {-1, 0}, 7: {1, 0}}

// motion is the pointer at x, y.
func (v *view) motion(x, y float64) {
	p := image.Pt(int(x), int(y))
	if v.ui.dialog {
		_, _, bs := dialogRects(&v.lay, &v.ui.dlg)
		hit := -1
		for i, r := range bs {
			if p.In(r) {
				hit = i
			}
		}
		if hit != v.ui.dialogHover {
			v.ui.dialogHover = hit
			v.uiDirty, v.needDraw = true, true
		}
		return
	}
	v.hover(v.lay.button(p))
	if v.mouseDown {
		v.touch(TouchMove, 0, x, y)
	}
}

func (v *view) hover(i int) {
	if i != v.ui.hover {
		v.ui.hover, v.hoverAt = i, time.Now()
		if v.ui.tip {
			v.ui.tip = false
		}
		v.uiDirty, v.needDraw = true, true
	}
}

// Scrolling, in notches of the wheel: of the touchpad, one that drags this
// far; of a wheel, a swipe of this.
const (
	dragPerNotch  = 10.0
	swipePerNotch = 40.0
	dragIdle      = 120 * time.Millisecond // the fingers have left the touchpad
	wheelPinch    = 1.1                    // the scale of a notch with Ctrl
	wheelIdle     = 300 * time.Millisecond
	pinchStart    = 120.0 // pixels between the fingers when a pinch begins
)

// scroll is a scroll of dx, dy notches (right, down) at x, y; discrete if
// a wheel's.
func (v *view) scroll(dx, dy, x, y float64, ctrl, discrete bool) {
	if v.mouseDown || v.ui.dialog || (v.pinch.on && !v.pinch.wheel) || !v.onScreen(x, y) && !v.drag.on && !v.pinch.on {
		return
	}
	now := time.Now()
	if ctrl {
		v.endDrag()
		if !v.pinch.on {
			v.pinch.on, v.pinch.wheel, v.pinch.x, v.pinch.y, v.pinch.scale = true, true, x, y, 1
			v.fingers(TouchDown)
		}
		v.pinch.scale = min(max(v.pinch.scale*math.Pow(wheelPinch, -dy-dx), 0.1), 8)
		v.pinch.last = now
		v.fingers(TouchMove)
		return
	}
	if v.pinch.on {
		v.endPinch()
	}
	// The content follows the finger: a scroll down is a finger that goes
	// up. A wheel's notch moves it further, in steps a frame apart: Android
	// takes the moves of a frame as one, and a list drags from the move past
	// the touch slop on and scrolls from the one after. The finger stays
	// until the scrolling stops (dragIdle), and leaves where it is, so that
	// Android flings nothing: a swipe of a notch at once was a fling of
	// pages (trackballs' notches come fast).
	if !v.drag.on {
		v.startDrag(x, y)
	}
	d := dragPerNotch * v.scale
	if discrete {
		d = swipePerNotch * v.scale
	}
	tx, ty := v.drag.tx-dx*d, v.drag.ty-dy*d
	if !v.onScreen(tx, ty) {
		// At the screen's edge: the finger leaves, and comes back where
		// the pointer is.
		v.endDrag()
		v.startDrag(x, y)
		tx, ty = x-dx*d, y-dy*d
	}
	v.drag.tx, v.drag.ty, v.drag.last = tx, ty, now
	if !discrete {
		v.drag.x, v.drag.y = tx, ty
		v.touch(TouchMove, 0, tx, ty)
		return
	}
	v.drag.step = d / glideSteps
	v.glide(now)
}

// glideSteps are the moves of a wheel's notch, glideStep apart.
const (
	glideSteps = 4
	glideStep  = 16 * time.Millisecond
)

func (v *view) startDrag(x, y float64) {
	v.drag.on, v.drag.x, v.drag.y, v.drag.tx, v.drag.ty = true, x, y, x, y
	v.touch(TouchDown, 0, x, y)
}

func (v *view) gliding() bool { return v.drag.on && (v.drag.x != v.drag.tx || v.drag.y != v.drag.ty) }

// glide moves the dragging finger a step on to where it goes.
func (v *view) glide(now time.Time) {
	ddx, ddy := v.drag.tx-v.drag.x, v.drag.ty-v.drag.y
	dist := math.Hypot(ddx, ddy)
	if dist == 0 {
		return
	}
	if dist > v.drag.step*1.001 {
		ddx, ddy = ddx*v.drag.step/dist, ddy*v.drag.step/dist
		v.drag.x += ddx
		v.drag.y += ddy
	} else {
		v.drag.x, v.drag.y = v.drag.tx, v.drag.ty
	}
	v.drag.last, v.drag.next = now, now.Add(glideStep)
	v.touch(TouchMove, 0, v.drag.x, v.drag.y)
}

func (v *view) endDrag() {
	if v.drag.on {
		v.drag.on = false
		v.touch(TouchUp, 0, v.drag.x, v.drag.y)
	}
}

// fingers puts the pinch's two fingers on either side of its middle.
func (v *view) fingers(kind uint8) {
	d := pinchStart * v.scale * v.pinch.scale / 2
	v.touch(kind, 0, v.pinch.x-d, v.pinch.y)
	v.touch(kind, 1, v.pinch.x+d, v.pinch.y)
}

func (v *view) endPinch() {
	if v.pinch.on {
		v.pinch.on = false
		v.fingers(TouchUp)
	}
}

// gesturePinch is XInput's pinch of the touchpad: scale since it began,
// the middle moved by dx, dy.
func (v *view) gesturePinch(phase int, x, y, dx, dy, scale float64, cancelled bool) {
	switch phase {
	case xiPinchBegin:
		if v.mouseDown || v.ui.dialog || !v.onScreen(x, y) {
			return
		}
		v.endDrag()
		v.endPinch()
		v.pinch.on, v.pinch.wheel, v.pinch.x, v.pinch.y, v.pinch.scale = true, false, x, y, 1
		v.fingers(TouchDown)
	case xiPinchUpdate:
		if !v.pinch.on || v.pinch.wheel {
			return
		}
		v.pinch.x += dx
		v.pinch.y += dy
		v.pinch.scale = min(max(scale, 0.1), 8)
		v.fingers(TouchMove)
	case xiPinchEnd:
		if v.pinch.on && !v.pinch.wheel {
			v.endPinch()
		}
	}
}

// gestureSwipe is XInput's swipe of three fingers or more: back or forward,
// as in a browser, where the desktop leaves it to the window.
func (v *view) gestureSwipe(phase int, dx float64, cancelled bool) {
	switch phase {
	case xiSwipeBegin:
		v.swipeDX = 0
	case xiSwipeUpdate:
		v.swipeDX += dx
	case xiSwipeEnd:
		if cancelled || v.ui.dialog {
			return
		}
		switch t := 100 * v.scale; {
		case v.swipeDX > t:
			v.press(KeyBack)
		case v.swipeDX < -t:
			v.press(KeyForward)
		}
	}
}

// touchScreen is a finger of a touch screen.
func (v *view) touchScreen(phase int, id uint32, x, y float64) {
	switch phase {
	case xiTouchBegin:
		if v.ui.dialog || !v.onScreen(x, y) || len(v.touches) >= Fingers {
			return
		}
		used := map[uint8]bool{}
		for _, s := range v.touches {
			used[s] = true
		}
		if v.mouseDown || v.drag.on || v.pinch.on {
			used[0] = true
		}
		if v.pinch.on {
			used[1] = true
		}
		for s := uint8(0); s < Fingers; s++ {
			if !used[s] {
				v.touches[id] = s
				v.touch(TouchDown, s, x, y)
				return
			}
		}
	case xiTouchUpdate:
		if s, ok := v.touches[id]; ok {
			v.touch(TouchMove, s, x, y)
		}
	case xiTouchEnd:
		if s, ok := v.touches[id]; ok {
			delete(v.touches, id)
			v.touch(TouchUp, s, x, y)
		}
	}
}

// Shortcuts with Ctrl+Shift, by Linux key code: the toolbar's.
var shortcuts = map[uint16]func(v *view) uint16{
	25:  func(*view) uint16 { return KeyPower },      // P
	103: func(*view) uint16 { return KeyVolumeUp },   // up
	108: func(*view) uint16 { return KeyVolumeDown }, // down
	14:  func(*view) uint16 { return KeyBack },       // backspace
	35:  func(*view) uint16 { return KeyHome },       // H
	24:  func(*view) uint16 { return KeyAppSelect },  // O
	105: func(v *view) uint16 { v.rotate(1); return 0 },
	106: func(v *view) uint16 { v.rotate(-1); return 0 },
	38:  func(v *view) uint16 { v.openMap(); return 0 },     // L
	23:  func(v *view) uint16 { v.showDevices(); return 0 }, // I
}

// key is a key pressed or let go: X's key codes are evdev's, which are
// Linux's, plus 8.
func (v *view) key(code uint8, down bool, state uint32) {
	if code < 8 {
		return
	}
	lk := uint16(code) - 8
	v.syncModifiers(state, code)
	if v.ui.dialog {
		if down {
			switch lk {
			case 1: // escape
				v.answer(0)
			case 28, 96: // enter
				v.answer(len(v.ui.dlg.buttons) - 1)
			}
		}
		return
	}
	if !down {
		if v.imeKey(code, false, state) {
			return // IBus took its press
		}
		if k, ok := v.held[code]; ok {
			delete(v.held, code)
			v.c.Input(Event{Kind: KeyUp, Code: k})
		} else if v.keys[code] {
			delete(v.keys, code)
			v.c.Input(Event{Kind: KeyUp, Code: lk})
		}
		return
	}
	if state&(xControl|xShift) == xControl|xShift {
		if f, ok := shortcuts[lk]; ok {
			if k := f(v); k != 0 {
				v.held[code] = k
				v.c.Input(Event{Kind: KeyDown, Code: k})
			}
			return
		}
	}
	if !v.keys[code] && v.imeKey(code, true, state) {
		return // IBus took it: text for the device's editor
	}
	if !v.keys[code] {
		v.keys[code] = true
		v.c.Input(Event{Kind: KeyDown, Code: lk})
	}
}

// releaseAll lets go of what is held: the window lost the keyboard, or the
// dialog came.
// modifierMasks are the X modifiers of the guest's modifier keys, by
// Linux's codes.
var modifierMasks = map[uint16]uint32{
	29: xControl, 97: xControl, // KEY_LEFTCTRL, KEY_RIGHTCTRL
	42: xShift, 54: xShift, // KEY_LEFTSHIFT, KEY_RIGHTSHIFT
	56:  xMod1,             // KEY_LEFTALT (right Alt may be AltGr)
	125: xMod4, 126: xMod4, // KEY_LEFTMETA, KEY_RIGHTMETA
}

// syncModifiers lets go of the guest's modifier keys that X says are up
// (state, as of an event of the pointer or of key code except): the
// desktop keeps the release of a key that began its own shortcut, as
// Ctrl+Space or Super+Space that change its input method, and the guest
// had Ctrl held for ever, which made letters shortcuts.
func (v *view) syncModifiers(state uint32, except uint8) {
	for code := range v.keys {
		if code == except {
			continue
		}
		if m, ok := modifierMasks[uint16(code)-8]; ok && state&m == 0 {
			delete(v.keys, code)
			v.c.Input(Event{Kind: KeyUp, Code: uint16(code) - 8})
		}
	}
}

func (v *view) releaseAll() {
	for code := range v.keys {
		v.c.Input(Event{Kind: KeyUp, Code: uint16(code) - 8})
	}
	for _, k := range v.held {
		v.c.Input(Event{Kind: KeyUp, Code: k})
	}
	if v.toolKey != 0 {
		v.c.Input(Event{Kind: KeyUp, Code: v.toolKey})
		v.toolKey = 0
	}
	clear(v.keys)
	clear(v.held)
	clear(v.ime.took)
	if v.mouseDown {
		v.mouseDown = false
		v.c.Input(Event{Kind: TouchUp, Slot: 0})
	}
	v.endDrag()
	v.endPinch()
	for id, s := range v.touches {
		v.c.Input(Event{Kind: TouchUp, Slot: s})
		delete(v.touches, id)
	}
}

const tipDelay = 600 * time.Millisecond

func (v *view) timers(now time.Time) {
	if v.gliding() {
		if !now.Before(v.drag.next) {
			v.glide(now)
		}
	} else if v.drag.on && now.Sub(v.drag.last) >= dragIdle {
		v.endDrag()
	}
	if v.pinch.on && v.pinch.wheel && now.Sub(v.pinch.last) >= wheelIdle {
		v.endPinch()
	}
	if v.ui.hover >= 0 && !v.ui.tip && v.ui.pressed < 0 && !v.ui.dialog && now.Sub(v.hoverAt) >= tipDelay {
		v.ui.tip = true
		v.uiDirty, v.needDraw = true, true
	}
}

// nextTimer is how long until timers has something to do.
func (v *view) nextTimer(now time.Time) (time.Duration, bool) {
	var at []time.Time
	if v.gliding() {
		at = append(at, v.drag.next)
	} else if v.drag.on {
		at = append(at, v.drag.last.Add(dragIdle))
	}
	if v.pinch.on && v.pinch.wheel {
		at = append(at, v.pinch.last.Add(wheelIdle))
	}
	if v.ui.hover >= 0 && !v.ui.tip && v.ui.pressed < 0 && !v.ui.dialog {
		at = append(at, v.hoverAt.Add(tipDelay))
	}
	if len(at) == 0 {
		return 0, false
	}
	first := at[0]
	for _, t := range at[1:] {
		if t.Before(first) {
			first = t
		}
	}
	return max(first.Sub(now), 0), true
}

// events handles the X server's events; false if there were none.
func (v *view) events() bool {
	any := false
	var next uintptr
	var nextB []byte
	for {
		var e uintptr
		var b []byte
		if next != 0 {
			e, b, next, nextB = next, nextB, 0, nil
		} else {
			e, b = v.x.event()
		}
		if e == 0 {
			return any
		}
		any = true
		typ := b[0] & 0x7f
		if typ == xKeyRelease {
			// A key that repeats is let go and pressed at the same time:
			// the guest repeats keys itself.
			n, nb := v.x.event()
			if n != 0 && nb[0]&0x7f == xKeyPress && nb[1] == b[1] && le.Uint32(nb[4:]) == le.Uint32(b[4:]) {
				v.imeRepeat(nb[1], uint32(le.Uint16(nb[28:])))
				v.x.free(n)
				v.x.free(e)
				continue
			}
			next, nextB = n, nb
		}
		v.handle(typ, b)
		v.x.free(e)
		if v.done {
			if next != 0 {
				v.x.free(next)
			}
			return any
		}
	}
}

func fp1616(b []byte) float64 { return float64(int32(le.Uint32(b))) / 65536 }

func (v *view) handle(typ uint8, b []byte) {
	switch typ {
	case xKeyPress, xKeyRelease, xButtonPress, xButtonRelease:
		v.ime.time = le.Uint32(b[4:])
	}
	if v.ime.clip.handle(typ, b) {
		return
	}
	switch typ {
	case xKeyPress, xKeyRelease:
		v.key(b[1], typ == xKeyPress, uint32(le.Uint16(b[28:])))
	case xButtonPress, xButtonRelease:
		v.button(int(b[1]), typ == xButtonPress, float64(int16(le.Uint16(b[24:]))), float64(int16(le.Uint16(b[26:]))), uint32(le.Uint16(b[28:])))
	case xMotionNotify:
		v.motion(float64(int16(le.Uint16(b[24:]))), float64(int16(le.Uint16(b[26:]))))
	case xLeaveNotify:
		v.hover(-1)
	case xFocusIn:
		v.windowFocus(true)
	case xFocusOut:
		v.releaseAll()
		v.windowFocus(false)
	case xMappingNotify:
		v.loadKeymap()
	case xExpose:
		if le.Uint16(b[16:]) == 0 {
			v.needDraw = true
		}
	case xConfigure:
		if le.Uint32(b[8:]) != v.win {
			return
		}
		if w, h := int(le.Uint16(b[20:])), int(le.Uint16(b[22:])); w != v.lay.w || h != v.lay.h {
			v.relayout(w, h)
			v.setHints(h)
		}
		v.imeCursor() // moved, or the screen is another size
	case xClientMessage:
		if le.Uint32(b[8:]) == v.x.atom("WM_PROTOCOLS") && le.Uint32(b[12:]) == v.x.atom("WM_DELETE_WINDOW") {
			v.done = true
		}
	case xGenericEvent:
		if v.x.xiOpcode != 0 && b[1] == v.x.xiOpcode && len(b) >= 52 {
			v.xinput(b)
		}
	}
}

// xinput handles an event of XInput 2 (the layouts of xcb's xinput.h, with
// its full_sequence at 32).
func (v *view) xinput(b []byte) {
	typ := int(le.Uint16(b[8:]))
	x, y := fp1616(b[44:]), fp1616(b[48:])
	switch typ {
	case xiButtonPress, xiButtonRelease:
		if len(b) < 84 {
			return
		}
		btn := int(le.Uint32(b[16:]))
		if le.Uint32(b[60:])&xiPointerEmulated != 0 {
			return // a wheel's buttons, which the valuators have
		}
		v.button(btn, typ == xiButtonPress, x, y, le.Uint32(b[76:]))
	case xiMotion:
		if len(b) < 84 {
			return
		}
		v.motion(x, y)
		if dx, dy, discrete, ok := v.scrollValuators(b); ok {
			v.scroll(dx, dy, x, y, le.Uint32(b[76:])&xControl != 0, discrete)
		}
	case xiEnter:
		// The valuators went on elsewhere: from here on, deltas.
		src := le.Uint16(b[16:])
		for k := range v.lastVal {
			if k[0] == src {
				delete(v.lastVal, k)
			}
		}
	case xiLeave:
		v.hover(-1)
	case xiTouchBegin, xiTouchUpdate, xiTouchEnd:
		v.touchScreen(typ, le.Uint32(b[16:]), x, y)
	case xiPinchBegin, xiPinchUpdate, xiPinchEnd:
		if len(b) < 104 {
			return
		}
		v.gesturePinch(typ, x, y, fp1616(b[52:]), fp1616(b[56:]), fp1616(b[68:]), le.Uint32(b[100:])&xiGestureCancelled != 0)
	case xiSwipeBegin, xiSwipeUpdate, xiSwipeEnd:
		if len(b) < 96 {
			return
		}
		v.gestureSwipe(typ, fp1616(b[52:]), le.Uint32(b[92:])&xiGestureCancelled != 0)
	}
}

// scrollValuators reads how far a motion scrolled, in notches; discrete if
// by whole notches (a wheel's).
func (v *view) scrollValuators(b []byte) (dx, dy float64, discrete, ok bool) {
	src := le.Uint16(b[56:])
	classes := v.scrolls[src]
	if len(classes) == 0 {
		return 0, 0, false, false
	}
	vals := valuators(b)
	discrete = true
	for num, val := range vals {
		c, isScroll := classes[num]
		if !isScroll {
			continue
		}
		key := [2]uint16{src, num}
		last, known := v.lastVal[key]
		v.lastVal[key] = val
		if !known {
			continue
		}
		n := (val - last) / c.increment
		if n == 0 {
			continue
		}
		if math.Abs(n-math.Round(n)) > 1e-6 {
			discrete = false
		}
		if c.vertical {
			dy += n
		} else {
			dx += n
		}
		ok = true
	}
	return dx, dy, discrete, ok
}

// valuators are the valuators of a device event, by number.
func valuators(b []byte) map[uint16]float64 {
	buttonsLen, valsLen := int(le.Uint16(b[52:])), int(le.Uint16(b[54:]))
	maskAt := 84 + 4*buttonsLen
	valAt := maskAt + 4*valsLen
	if len(b) < valAt {
		return nil
	}
	out := map[uint16]float64{}
	for i := 0; i < 32*valsLen; i++ {
		if b[maskAt+i/8]&(1<<(i%8)) == 0 {
			continue
		}
		if len(b) < valAt+8 {
			break
		}
		out[uint16(i)] = float64(int32(le.Uint32(b[valAt:]))) + float64(le.Uint32(b[valAt+4:]))/(1<<32)
		valAt += 8
	}
	return out
}

// isDmabuf reports whether fd is a dma-buf (the GPU's memory), not a memfd.
func isDmabuf(fd int) bool {
	var st unix.Stat_t
	return unix.Fstat(fd, &st) == nil && st.Mode&unix.S_IFMT != unix.S_IFREG
}
