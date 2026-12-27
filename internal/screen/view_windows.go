package screen

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The viewer of Windows: a window of the screen's aspect with the screen,
// a child window that Vulkan draws into (vulkan_windows.go), and a toolbar
// on its right: a button for each hardware key and for turning the device,
// as the SDK's emulator has. The Device menu has them too, with the
// emulator's shortcuts (Ctrl+P, Ctrl+H, Ctrl+Left...); other keys go to the
// keyboard, as Linux's codes from their scan codes, or, while the device has
// an editor, to Windows's input methods and the device's (ime_windows.go).
//
// The mouse is a finger on the touch panel, and so is each finger on a
// touch screen (WM_POINTER: pinches are pinches). The wheel and two
// fingers on a touchpad drag one finger, which lifts once they stop; a
// pinch on a touchpad (which Windows sends as Ctrl and the wheel), or
// Ctrl and a mouse's wheel, moves two fingers apart or together around the
// pointer. The mouse's side buttons are Back and Forward. A turned device
// shows its screen turned in a window of the other aspect, and touches go
// where they are on the turned screen.

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	gdi32    = windows.NewLazySystemDLL("gdi32.dll")
	imm32    = windows.NewLazySystemDLL("imm32.dll")
	comctl32 = windows.NewLazySystemDLL("comctl32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	pRegisterClassEx          = user32.NewProc("RegisterClassExW")
	pCreateWindowEx           = user32.NewProc("CreateWindowExW")
	pDefWindowProc            = user32.NewProc("DefWindowProcW")
	pDestroyWindow            = user32.NewProc("DestroyWindow")
	pShowWindow               = user32.NewProc("ShowWindow")
	pGetMessage               = user32.NewProc("GetMessageW")
	pTranslateMessage         = user32.NewProc("TranslateMessage")
	pDispatchMessage          = user32.NewProc("DispatchMessageW")
	pPostMessage              = user32.NewProc("PostMessageW")
	pSendMessage              = user32.NewProc("SendMessageW")
	pPostQuitMessage          = user32.NewProc("PostQuitMessage")
	pGetClientRect            = user32.NewProc("GetClientRect")
	pGetWindowRect            = user32.NewProc("GetWindowRect")
	pSetWindowPos             = user32.NewProc("SetWindowPos")
	pMoveWindow               = user32.NewProc("MoveWindow")
	pAdjustWindowRectExForDpi = user32.NewProc("AdjustWindowRectExForDpi")
	pGetDpiForWindow          = user32.NewProc("GetDpiForWindow")
	pSetProcessDpiAwareCtx    = user32.NewProc("SetProcessDpiAwarenessContext")
	pLoadCursor               = user32.NewProc("LoadCursorW")
	pSetCapture               = user32.NewProc("SetCapture")
	pReleaseCapture           = user32.NewProc("ReleaseCapture")
	pGetCapture               = user32.NewProc("GetCapture")
	pSetFocus                 = user32.NewProc("SetFocus")
	pCreateMenu               = user32.NewProc("CreateMenu")
	pCreatePopupMenu          = user32.NewProc("CreatePopupMenu")
	pAppendMenu               = user32.NewProc("AppendMenuW")
	pSetMenu                  = user32.NewProc("SetMenu")
	pCreateAcceleratorTable   = user32.NewProc("CreateAcceleratorTableW")
	pDestroyAcceleratorTable  = user32.NewProc("DestroyAcceleratorTable")
	pTranslateAccelerator     = user32.NewProc("TranslateAcceleratorW")
	pMessageBox               = user32.NewProc("MessageBoxW")
	pSetTimer                 = user32.NewProc("SetTimer")
	pKillTimer                = user32.NewProc("KillTimer")
	pScreenToClient           = user32.NewProc("ScreenToClient")
	pMonitorFromWindow        = user32.NewProc("MonitorFromWindow")
	pGetMonitorInfo           = user32.NewProc("GetMonitorInfoW")
	pGetPointerType           = user32.NewProc("GetPointerType")
	pGetMessageExtraInfo      = user32.NewProc("GetMessageExtraInfo")
	pBeginPaint               = user32.NewProc("BeginPaint")
	pEndPaint                 = user32.NewProc("EndPaint")
	pFillRect                 = user32.NewProc("FillRect")
	pDrawText                 = user32.NewProc("DrawTextW")
	pGetSysColor              = user32.NewProc("GetSysColor")
	pInvalidateRect           = user32.NewProc("InvalidateRect")
	pIsIconic                 = user32.NewProc("IsIconic")
	pSetForegroundWindow      = user32.NewProc("SetForegroundWindow")

	pCreateFont       = gdi32.NewProc("CreateFontW")
	pDeleteObject     = gdi32.NewProc("DeleteObject")
	pSelectObject     = gdi32.NewProc("SelectObject")
	pSetTextColor     = gdi32.NewProc("SetTextColor")
	pSetBkMode        = gdi32.NewProc("SetBkMode")
	pCreateSolidBrush = gdi32.NewProc("CreateSolidBrush")
	pRoundRect        = gdi32.NewProc("RoundRect")
	pGetStockObject   = gdi32.NewProc("GetStockObject")
	pImmAssociateCtx  = imm32.NewProc("ImmAssociateContext")
	pInitCommonCtrls  = comctl32.NewProc("InitCommonControlsEx")
	pGetModuleHandle  = kernel32.NewProc("GetModuleHandleW")
)

const (
	wmDestroy        = 0x0002
	wmSize           = 0x0005
	wmSetFocus       = 0x0007
	wmKillFocus      = 0x0008
	wmPaint          = 0x000f
	wmClose          = 0x0010
	wmEraseBkgnd     = 0x0014
	wmGetMinMaxInfo  = 0x0024
	wmSetFont        = 0x0030
	wmDrawItem       = 0x002b
	wmKeyDown        = 0x0100
	wmKeyUp          = 0x0101
	wmSysKeyDown     = 0x0104
	wmSysKeyUp       = 0x0105
	wmSysChar        = 0x0106
	wmCommand        = 0x0111
	wmTimer          = 0x0113
	wmMouseMove      = 0x0200
	wmLButtonDown    = 0x0201
	wmLButtonUp      = 0x0202
	wmMouseWheel     = 0x020a
	wmXButtonDown    = 0x020b
	wmXButtonUp      = 0x020c
	wmMouseHWheel    = 0x020e
	wmSizing         = 0x0214
	wmCaptureChanged = 0x0215
	wmPointerUpdate  = 0x0245
	wmPointerDown    = 0x0246
	wmPointerUp      = 0x0247
	wmPointerCapture = 0x024c
	wmDpiChanged     = 0x02e0
	wmApp            = 0x8000

	wsOverlappedWindow = 0x00cf0000
	wsChild            = 0x40000000
	wsVisible          = 0x10000000
	wsClipChildren     = 0x02000000
	wsClipSiblings     = 0x04000000
	wsPopup            = 0x80000000
	bsOwnerDraw        = 0xb

	swpNoMove   = 0x2
	swpNoZOrder = 0x4
	swpNoActive = 0x10

	timerWheel = 1
	timerPinch = 2

	ptTouch = 2
	ptPen   = 3

	vkF4 = 0x73
)

type winPoint struct{ X, Y int32 }

type winRect struct{ Left, Top, Right, Bottom int32 }

func (r winRect) w() int32 { return r.Right - r.Left }
func (r winRect) h() int32 { return r.Bottom - r.Top }

type winMsg struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      winPoint
	private uint32
}

type wndClassEx struct {
	size       uint32
	style      uint32
	wndProc    uintptr
	clsExtra   int32
	wndExtra   int32
	instance   uintptr
	icon       uintptr
	cursor     uintptr
	background uintptr
	menuName   *uint16
	className  *uint16
	iconSm     uintptr
}

type paintStruct struct {
	hdc       uintptr
	erase     int32
	rc        winRect
	restore   int32
	incUpdate int32
	reserved  [32]byte
}

type drawItemStruct struct {
	ctlType, ctlID, itemID, itemAction, itemState uint32
	hwndItem, hdc                                 uintptr
	rc                                            winRect
	itemData                                      uintptr
}

type monitorInfo struct {
	size          uint32
	monitor, work winRect
	flags         uint32
}

type toolInfo struct { // TTTOOLINFOW, as of comctl32 4.70 (TTTOOLINFOW_V2_SIZE)
	size   uint32
	flags  uint32
	hwnd   uintptr
	id     uintptr
	rect   winRect
	inst   uintptr
	text   *uint16
	lParam uintptr
}

type accel struct {
	virt uint8
	_    uint8
	key  uint16
	cmd  uint16
}

func wstr(s string) *uint16 {
	p, _ := windows.UTF16PtrFromString(s)
	return p
}

func loword(x uintptr) int32 { return int32(int16(uint16(x))) }
func hiword(x uintptr) int32 { return int32(int16(uint16(x >> 16))) }

// winAction is an item of the Device menu: its title, its shortcut (a
// virtual key with Ctrl, and Shift if shift), and what it does.
type winAction struct {
	title    string
	key      uint16
	shift    bool
	shortcut string
	do       func(*winView)
}

const cmdBase = 1000 // command IDs: cmdBase + the index of the action

var winActions = func() []winAction {
	key := func(code uint16, hold time.Duration) func(*winView) {
		return func(v *winView) { v.press(code, hold) }
	}
	return []winAction{
		{title: "Power", key: 'P', shortcut: "Ctrl+P", do: key(KeyPower, 0)},
		{title: "Power (Long Press)", do: key(KeyPower, 1500*time.Millisecond)},
		{title: "Volume Up", key: 0xbb /* = */, shortcut: "Ctrl+=", do: key(KeyVolumeUp, 0)},
		{title: "Volume Down", key: 0xbd /* - */, shortcut: "Ctrl+-", do: key(KeyVolumeDown, 0)},
		{},
		{title: "Back", key: 0x08, shortcut: "Ctrl+Backspace", do: key(KeyBack, 0)},
		{title: "Home", key: 'H', shortcut: "Ctrl+H", do: key(KeyHome, 0)},
		{title: "Overview", key: 'O', shortcut: "Ctrl+O", do: key(KeyAppSelect, 0)},
		{},
		{title: "Rotate Left", key: 0x25, shortcut: "Ctrl+Left", do: func(v *winView) { v.rotate(1) }},
		{title: "Rotate Right", key: 0x27, shortcut: "Ctrl+Right", do: func(v *winView) { v.rotate(-1) }},
		{},
		{title: "Shut Down…", do: func(v *winView) { v.shutdown() }},
	}
}()

// winToolbar is the toolbar: actions by title, with the glyph of Segoe
// Fluent Icons (Segoe MDL2 Assets on Windows 10) they show, or a short
// title without those fonts.
var winToolbar = []struct {
	action string
	glyph  rune
	short  string
}{
	{"Power", 0xe7e8, "Pwr"},
	{"Volume Up", 0xe995, "Vol+"},
	{"Volume Down", 0xe993, "Vol-"},
	{"Rotate Left", 0xe7a7, "RotL"},
	{"Rotate Right", 0xe7a6, "RotR"},
	{"Back", 0xe72b, "Back"},
	{"Home", 0xe80f, "Home"},
	{"Overview", 0xe7c4, "Apps"},
	{"Shut Down…", 0xe711, "Off"},
}

// Sizes at 96 dpi.
const (
	toolW    = 48
	toolBtn  = 36
	toolPadW = 6
	pinchGap = 80 // between the fingers when a pinch begins
	wheelPx  = 48 // a notch of the wheel drags this far
)

type winView struct {
	c         *Client
	gpuFailed bool // said that the GPU's buffers cannot be shown
	o         Options
	mode      Mode
	rot       int

	inst, main, scr, tip uintptr
	buttons              []uintptr
	font, brush, pressed uintptr
	glyphs               bool
	accel                uintptr
	r                    *renderer
	drawErr              error
	dpi                  uint32

	mu   sync.Mutex
	todo []any

	surfaces map[uint32]Added
	cur      Show // what is on the screen (ID 0: nothing)

	owners [Fingers]uint64 // who has each finger: 0 none, a pointer's ID + 1, or one of own*
	keys   map[uint16]bool // keys that the guest has down
	ime    winIME          // the device's editor (ime_windows.go)
	mouse  struct {
		on   bool
		x, y float64
	}
	wheel struct {
		on   bool
		x, y float64
	}
	pinch struct {
		on    bool
		x, y  float64
		scale float64
	}
}

// Owners of fingers that are not touches.
const (
	ownMouse = 1 << 40
	ownWheel = ownMouse + 1
	ownPinch = ownMouse + 2 // and ownPinch+1
)

var (
	theWinView *winView
	winProcs   struct {
		once       sync.Once
		main, scr  uintptr
		registered error
	}
	winTestHook func(v *winView) // started with the window (tests), on another goroutine
)

// View shows the screen of name in a window until the window is closed or
// the screen goes. It takes the thread it runs on for the window.
func View(name, title string, o Options) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	c, err := Dial(name)
	if err != nil {
		return err
	}
	defer c.Close()
	if err := loadVulkan(); err != nil {
		return err
	}
	pSetProcessDpiAwareCtx.Call(^uintptr(3)) // DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 (-4)
	v := &winView{c: c, o: o, mode: c.Mode, rot: c.Rotation, surfaces: map[uint32]Added{}, keys: map[uint16]bool{}}
	theWinView = v
	defer func() { theWinView = nil }()
	if err := v.setup(title); err != nil {
		return err
	}
	defer v.teardown()
	go v.receive()
	if winTestHook != nil {
		go winTestHook(v)
	}
	var m winMsg
	for {
		r, _, _ := pGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		if v.accel != 0 && v.main != 0 {
			if r, _, _ := pTranslateAccelerator.Call(v.main, v.accel, uintptr(unsafe.Pointer(&m))); r != 0 {
				continue
			}
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		pDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}
	return nil
}

// receive takes what the screen sends to the window's thread.
func (v *winView) receive() {
	for {
		m := v.c.Next()
		v.mu.Lock()
		v.todo = append(v.todo, m)
		main := v.main
		v.mu.Unlock()
		pPostMessage.Call(main, wmApp, 0, 0)
		if _, ok := m.(Closed); ok {
			return
		}
	}
}

// onWindow runs f on the window's thread.
func (v *winView) onWindow(f func()) {
	v.mu.Lock()
	v.todo = append(v.todo, f)
	main := v.main
	v.mu.Unlock()
	pPostMessage.Call(main, wmApp, 0, 0)
}

func (v *winView) runTodo() {
	v.mu.Lock()
	todo := v.todo
	v.todo = nil
	v.mu.Unlock()
	var last *Show
	for _, m := range todo {
		switch m := m.(type) {
		case Added:
			if old, ok := v.surfaces[m.ID]; ok {
				v.forget(m.ID, old)
			}
			v.surfaces[m.ID] = m
			if m.GPU != nil {
				err := v.r.addGPUSource(m.ID, m.GPU)
				windows.CloseHandle(windows.Handle(m.GPU.Handle)) // the import does not take it
				if err != nil && !v.gpuFailed {
					v.gpuFailed = true
					fmt.Fprintf(os.Stderr, "bacon: viewer: %v\n", err)
				}
				break
			}
			_, size := Memory(m.Surface)
			v.r.addSource(m.ID, m.Surface, size)
		case Forget:
			if s, ok := v.surfaces[m.ID]; ok {
				v.forget(m.ID, s)
			}
		case Show:
			last = &m // only the newest frame matters
		case func():
			m()
		case Rotated:
			v.turn(m.Rotation)
		case IMEMessage:
			v.imeMessage(m)
		case Closed:
			pDestroyWindow.Call(v.main)
			return
		}
	}
	if last == nil {
		return
	}
	v.show(*last)
	v.c.Shown(last.Seq)
}

// forget drops a buffer: the GPU reads it no more, then its view goes.
func (v *winView) forget(id uint32, s Added) {
	if v.cur.ID == id {
		v.cur = Show{}
		v.r.clear()
	}
	v.r.dropSource(id)
	Release(s.Surface)
	delete(v.surfaces, id)
}

// show puts a frame on the window.
func (v *winView) show(m Show) {
	if _, ok := v.surfaces[m.ID]; m.ID == 0 || !ok {
		v.cur = Show{}
		v.r.clear()
		v.draw(nil)
		return
	}
	v.cur = m
	v.draw(&frameCopy{id: m.ID, format: m.Format, width: m.Width, height: m.Height, pitch: m.Pitch, offset: m.Offset})
}

// draw draws the window again, taking f first if there is one.
func (v *winView) draw(f *frameCopy) {
	var uv [8]float32
	for i, c := range [4][2]float64{{0, 0}, {1, 0}, {0, 1}, {1, 1}} {
		x, y := screenPoint(v.rot, c[0], c[1])
		uv[2*i], uv[2*i+1] = float32(x), float32(y)
	}
	draw := v.r.draw
	if min, _, _ := pIsIconic.Call(v.main); min != 0 {
		draw = func(f *frameCopy, _ [8]float32) error { return v.r.takeOnly(f) }
	}
	if err := draw(f, uv); err != nil && v.drawErr == nil {
		v.drawErr = err
		fmt.Fprintf(os.Stderr, "bacon: viewer: %v\n", err)
	}
}

func (v *winView) scale(px int) int32 { return int32(px * int(v.dpi) / 96) }

func (v *winView) setup(title string) error {
	m := v.mode
	if m.Width <= 0 || m.Height <= 0 {
		return errors.New("screen: no mode")
	}
	h, _, _ := pGetModuleHandle.Call(0)
	v.inst = h
	if err := registerWinClasses(h); err != nil {
		return err
	}
	icc := struct{ size, classes uint32 }{8, 0x8} // ICC_BAR_CLASSES: tooltips
	pInitCommonCtrls.Call(uintptr(unsafe.Pointer(&icc)))

	menu := v.makeMenu()
	main, _, err := pCreateWindowEx.Call(0, uintptr(unsafe.Pointer(wstr("BaconViewer"))), uintptr(unsafe.Pointer(wstr(title))),
		wsOverlappedWindow|wsClipChildren, 0x80000000, 0x80000000, 400, 800, 0, menu, h, 0) // CW_USEDEFAULT
	if main == 0 {
		return fmt.Errorf("screen: CreateWindowEx: %w", err)
	}
	v.mu.Lock()
	v.main = main
	v.mu.Unlock()
	d, _, _ := pGetDpiForWindow.Call(main)
	v.dpi = uint32(max(d, 96))
	scr, _, err := pCreateWindowEx.Call(0, uintptr(unsafe.Pointer(wstr("BaconScreen"))), 0,
		wsChild|wsVisible|wsClipSiblings, 0, 0, 100, 100, main, 0, h, 0)
	if scr == 0 {
		return fmt.Errorf("screen: CreateWindowEx: %w", err)
	}
	v.scr = scr
	pImmAssociateCtx.Call(scr, 0) // keys are keys, not text for an IME, until the device has an editor (ime_windows.go)
	v.makeToolbar()
	v.accel = v.makeAccelerators()

	// The window: the screen's aspect, as large as fits (pixels at most
	// 1:1), in the middle of the work area.
	var mi monitorInfo
	mi.size = uint32(unsafe.Sizeof(mi))
	mon, _, _ := pMonitorFromWindow.Call(main, 2) // nearest
	pGetMonitorInfo.Call(mon, uintptr(unsafe.Pointer(&mi)))
	nc := v.frame()
	sw, sh := v.screenSize(mi.work, nc)
	ww, wh := sw+nc.w()+v.scale(toolW), sh+nc.h()
	x, y := mi.work.Left+(mi.work.w()-ww)/2, mi.work.Top+(mi.work.h()-wh)/2
	pSetWindowPos.Call(main, 0, uintptr(x), uintptr(y), uintptr(ww), uintptr(wh), swpNoZOrder)
	v.layout()

	r, err := newRenderer(h, scr)
	if err != nil {
		pDestroyWindow.Call(main)
		return err
	}
	v.r = r
	pShowWindow.Call(main, 5) // SW_SHOW
	pSetForegroundWindow.Call(main)
	pSetFocus.Call(scr)
	v.draw(nil)
	return nil
}

// screenSize is the largest size of the screen's aspect (turned) that fits
// the work area with the window's frame nc, pixels at most 1:1.
func (v *winView) screenSize(work, nc winRect) (int32, int32) {
	w, h := float64(v.mode.Width), float64(v.mode.Height)
	if v.rot%2 == 1 {
		w, h = h, w
	}
	maxW := float64(work.w()-nc.w()-v.scale(toolW)) * 0.9
	maxH := float64(work.h()-nc.h()) * 0.9
	s := min(1, maxW/w, maxH/h)
	return int32(w * s), int32(h * s)
}

// frame is the window's frame (the menu bar too) as a rectangle around an
// empty client area: its width and height are what the frame takes.
func (v *winView) frame() winRect {
	var r winRect
	pAdjustWindowRectExForDpi.Call(uintptr(unsafe.Pointer(&r)), wsOverlappedWindow|wsClipChildren, 1, 0, uintptr(v.dpi))
	return r
}

func registerWinClasses(inst uintptr) error {
	winProcs.once.Do(func() {
		winProcs.main = windows.NewCallback(func(hwnd, msg, wp, lp uintptr) uintptr {
			if v := theWinView; v != nil {
				if r, ok := v.mainProc(hwnd, uint32(msg), wp, lp); ok {
					return r
				}
			}
			r, _, _ := pDefWindowProc.Call(hwnd, msg, wp, lp)
			return r
		})
		winProcs.scr = windows.NewCallback(func(hwnd, msg, wp, lp uintptr) uintptr {
			if v := theWinView; v != nil {
				if r, ok := v.screenProc(hwnd, uint32(msg), wp, lp); ok {
					return r
				}
			}
			r, _, _ := pDefWindowProc.Call(hwnd, msg, wp, lp)
			return r
		})
		cursor, _, _ := pLoadCursor.Call(0, 32512) // IDC_ARROW
		bg, _, _ := pGetStockObject.Call(4)        // BLACK_BRUSH
		for _, c := range []struct {
			name string
			proc uintptr
			bg   uintptr
		}{{"BaconViewer", winProcs.main, 0 /* painted: paint */}, {"BaconScreen", winProcs.scr, bg}} {
			wc := wndClassEx{style: 0x3 /* CS_HREDRAW|CS_VREDRAW */, wndProc: c.proc, instance: inst, cursor: cursor,
				background: c.bg, className: wstr(c.name)}
			wc.size = uint32(unsafe.Sizeof(wc))
			if r, _, err := pRegisterClassEx.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
				winProcs.registered = fmt.Errorf("screen: RegisterClassEx: %w", err)
				return
			}
		}
	})
	return winProcs.registered
}

func (v *winView) makeMenu() uintptr {
	bar, _, _ := pCreateMenu.Call()
	dev, _, _ := pCreatePopupMenu.Call()
	for i, a := range winActions {
		if a.title == "" {
			pAppendMenu.Call(dev, 0x800, 0, 0) // MF_SEPARATOR
			continue
		}
		t := a.title
		if a.shortcut != "" {
			t += "\t" + a.shortcut
		}
		pAppendMenu.Call(dev, 0, uintptr(cmdBase+i), uintptr(unsafe.Pointer(wstr(t))))
	}
	pAppendMenu.Call(bar, 0x10 /* MF_POPUP */, dev, uintptr(unsafe.Pointer(wstr("&Device"))))
	return bar
}

func (v *winView) makeAccelerators() uintptr {
	var as []accel
	for i, a := range winActions {
		if a.key == 0 {
			continue
		}
		virt := uint8(1 | 8) // FVIRTKEY | FCONTROL
		if a.shift {
			virt |= 4
		}
		as = append(as, accel{virt: virt, key: a.key, cmd: uint16(cmdBase + i)})
	}
	h, _, _ := pCreateAcceleratorTable.Call(uintptr(unsafe.Pointer(&as[0])), uintptr(len(as)))
	return h
}

// iconFont is the font of the toolbar's glyphs, if there is one.
func iconFont() string {
	dir := filepath.Join(os.Getenv("WINDIR"), "Fonts")
	for _, f := range []struct{ file, face string }{{"SegoeIcons.ttf", "Segoe Fluent Icons"}, {"segmdl2.ttf", "Segoe MDL2 Assets"}} {
		if _, err := os.Stat(filepath.Join(dir, f.file)); err == nil {
			return f.face
		}
	}
	return ""
}

func (v *winView) makeFonts() {
	if v.font != 0 {
		pDeleteObject.Call(v.font)
	}
	face := iconFont()
	v.glyphs = face != ""
	size := v.scale(18)
	if !v.glyphs {
		face, size = "Segoe UI", v.scale(11)
	}
	v.font, _, _ = pCreateFont.Call(uintptr(-size), 0, 0, 0, 400, 0, 0, 0, 1 /* DEFAULT_CHARSET */, 0, 0, 5 /* CLEARTYPE */, 0,
		uintptr(unsafe.Pointer(wstr(face))))
}

func (v *winView) makeToolbar() {
	v.makeFonts()
	if v.brush == 0 {
		face, _, _ := pGetSysColor.Call(15) // COLOR_BTNFACE
		v.brush, _, _ = pCreateSolidBrush.Call(face)
		v.pressed, _, _ = pCreateSolidBrush.Call(shade(uint32(face), 0.85))
	}
	tip, _, _ := pCreateWindowEx.Call(0x8 /* WS_EX_TOPMOST */, uintptr(unsafe.Pointer(wstr("tooltips_class32"))), 0,
		wsPopup|0x1|0x2 /* TTS_ALWAYSTIP | TTS_NOPREFIX */, 0x80000000, 0x80000000, 0x80000000, 0x80000000, v.main, 0, v.inst, 0)
	v.tip = tip
	for _, it := range winToolbar {
		idx := -1
		for j, a := range winActions {
			if a.title == it.action {
				idx = j
			}
		}
		if idx < 0 {
			continue
		}
		b, _, _ := pCreateWindowEx.Call(0, uintptr(unsafe.Pointer(wstr("BUTTON"))), uintptr(unsafe.Pointer(wstr(it.action))),
			wsChild|wsVisible|bsOwnerDraw, 0, 0, 10, 10, v.main, uintptr(cmdBase+idx), v.inst, 0)
		v.buttons = append(v.buttons, b)
		if tip != 0 {
			a := winActions[idx]
			text := a.title
			if a.shortcut != "" {
				text += " (" + a.shortcut + ")"
			}
			ti := toolInfo{flags: 0x1 | 0x10 /* TTF_IDISHWND | TTF_SUBCLASS */, hwnd: v.main, id: b, text: wstr(text)}
			ti.size = uint32(unsafe.Sizeof(ti))
			pSendMessage.Call(tip, 0x0432 /* TTM_ADDTOOLW */, 0, uintptr(unsafe.Pointer(&ti)))
		}
	}
}

// shade is a COLORREF darker by f.
func shade(c uint32, f float64) uintptr {
	r, g, b := float64(c&0xff)*f, float64(c>>8&0xff)*f, float64(c>>16&0xff)*f
	return uintptr(uint32(r) | uint32(g)<<8 | uint32(b)<<16)
}

// layout puts the toolbar on the right of the client area and the screen
// in the middle of what is left, at its aspect: black bars where the window
// has another (maximized, snapped, or too short for the toolbar).
func (v *winView) layout() {
	var c winRect
	pGetClientRect.Call(v.main, uintptr(unsafe.Pointer(&c)))
	tw := v.scale(toolW)
	aw, ah := max(c.w()-tw, 1), max(c.h(), 1)
	w, h := float64(v.mode.Width), float64(v.mode.Height)
	if v.rot%2 == 1 {
		w, h = h, w
	}
	sw, sh := aw, int32(float64(aw)*h/w+0.5)
	if sh > ah {
		sw, sh = int32(float64(ah)*w/h+0.5), ah
	}
	sw, sh = max(sw, 1), max(sh, 1)
	pMoveWindow.Call(v.scr, uintptr((aw-sw)/2), uintptr((ah-sh)/2), uintptr(sw), uintptr(sh), 1)
	btn, pad := v.scale(toolBtn), v.scale(toolPadW)
	for i, b := range v.buttons {
		pMoveWindow.Call(b, uintptr(aw+(tw-btn)/2), uintptr(pad+int32(i)*(btn+pad)), uintptr(btn), uintptr(btn), 1)
	}
	pInvalidateRect.Call(v.main, 0, 1)
}

// paint paints the window around the screen: black, and the toolbar's
// background.
func (v *winView) paint(hwnd uintptr) {
	var ps paintStruct
	dc, _, _ := pBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
	var c winRect
	pGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&c)))
	tw := v.scale(toolW)
	left, right := c, c
	left.Right = max(c.Right-tw, 0)
	right.Left = left.Right
	black, _, _ := pGetStockObject.Call(4) // BLACK_BRUSH
	pFillRect.Call(dc, uintptr(unsafe.Pointer(&left)), black)
	pFillRect.Call(dc, uintptr(unsafe.Pointer(&right)), v.brush)
	pEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
}

// drawButton draws a button of the toolbar: its glyph, on a darker round
// rectangle while it is pressed.
func (v *winView) drawButton(d *drawItemStruct) {
	pFillRect.Call(d.hdc, uintptr(unsafe.Pointer(&d.rc)), v.brush)
	if d.itemState&1 != 0 { // ODS_SELECTED
		old, _, _ := pSelectObject.Call(d.hdc, v.pressed)
		pen, _, _ := pGetStockObject.Call(8) // NULL_PEN
		oldPen, _, _ := pSelectObject.Call(d.hdc, pen)
		r := v.scale(8)
		pRoundRect.Call(d.hdc, uintptr(d.rc.Left), uintptr(d.rc.Top), uintptr(d.rc.Right), uintptr(d.rc.Bottom), uintptr(r), uintptr(r))
		pSelectObject.Call(d.hdc, oldPen)
		pSelectObject.Call(d.hdc, old)
	}
	var text string
	for _, it := range winToolbar {
		if cmdBase+actionIndex(it.action) == int(d.ctlID) {
			text = it.short
			if v.glyphs {
				text = string(it.glyph)
			}
		}
	}
	oldFont, _, _ := pSelectObject.Call(d.hdc, v.font)
	color, _, _ := pGetSysColor.Call(18) // COLOR_BTNTEXT
	pSetTextColor.Call(d.hdc, color)
	pSetBkMode.Call(d.hdc, 1) // TRANSPARENT
	t, _ := windows.UTF16FromString(text)
	pDrawText.Call(d.hdc, uintptr(unsafe.Pointer(&t[0])), uintptr(len(t)-1), uintptr(unsafe.Pointer(&d.rc)), 0x1|0x4|0x20) // center, vcenter, single line
	pSelectObject.Call(d.hdc, oldFont)
}

func actionIndex(title string) int {
	for i, a := range winActions {
		if a.title == title {
			return i
		}
	}
	return -1000
}

func (v *winView) teardown() {
	if v.r != nil {
		for id, s := range v.surfaces {
			v.r.dropSource(id)
			Release(s.Surface)
		}
		v.r.destroy()
		v.r = nil
	}
	v.surfaces = map[uint32]Added{}
	if v.accel != 0 {
		pDestroyAcceleratorTable.Call(v.accel)
	}
	for _, o := range []uintptr{v.font, v.brush, v.pressed} {
		if o != 0 {
			pDeleteObject.Call(o)
		}
	}
}

func (v *winView) mainProc(hwnd uintptr, msg uint32, wp, lp uintptr) (uintptr, bool) {
	if hwnd != v.main {
		return 0, false
	}
	switch msg {
	case wmApp:
		v.runTodo()
		return 0, true
	case wmSize:
		v.layout()
		return 0, true
	case wmEraseBkgnd:
		return 1, true
	case wmPaint:
		v.paint(hwnd)
		return 0, true
	case wmSizing:
		v.keepAspect(wp, lparamAt[winRect](lp))
		return 1, true
	case wmGetMinMaxInfo:
		if v.dpi != 0 {
			nc := v.frame()
			mm := lparamAt[[5]winPoint](lp)
			mm[3] = winPoint{v.scale(160) + nc.w(), v.scale(toolPadW+len(winToolbar)*(toolBtn+toolPadW)) + nc.h()}
		}
		return 0, true
	case wmDpiChanged:
		v.dpi = uint32(hiword(wp))
		r := lparamAt[winRect](lp)
		v.makeFonts()
		pSetWindowPos.Call(hwnd, 0, uintptr(r.Left), uintptr(r.Top), uintptr(r.w()), uintptr(r.h()), swpNoZOrder|swpNoActive)
		for _, b := range v.buttons {
			pInvalidateRect.Call(b, 0, 1)
		}
		return 0, true
	case wmDrawItem:
		v.drawButton(lparamAt[drawItemStruct](lp))
		return 1, true
	case wmCommand:
		id := int(uint16(wp)) - cmdBase
		if id >= 0 && id < len(winActions) && winActions[id].do != nil {
			winActions[id].do(v)
			pSetFocus.Call(v.scr) // not the button's: keys are the guest's
		}
		return 0, true
	case wmSetFocus:
		pSetFocus.Call(v.scr)
		return 0, true
	case wmActivate:
		if uint16(wp) != 0 { // WA_ACTIVE, WA_CLICKACTIVE
			v.syncClipboard()
		}
		return 0, false
	case wmMouseWheel, wmMouseHWheel:
		v.wheelEvent(msg, wp, lp)
		return 0, true
	case wmClose:
		pDestroyWindow.Call(hwnd)
		return 0, true
	case wmDestroy:
		v.releaseAll()
		pPostQuitMessage.Call(0)
		return 0, true
	}
	return 0, false
}

func (v *winView) screenProc(hwnd uintptr, msg uint32, wp, lp uintptr) (uintptr, bool) {
	if hwnd != v.scr {
		return 0, false
	}
	switch msg {
	case wmEraseBkgnd:
		return 1, true
	case wmPaint:
		var ps paintStruct
		pBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		pEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		if v.r != nil {
			v.draw(nil)
		}
		return 0, true
	case wmSize:
		if v.r != nil {
			if err := v.r.makeSwapchain(); err != nil && v.drawErr == nil {
				v.drawErr = err
				fmt.Fprintf(os.Stderr, "bacon: viewer: %v\n", err)
			}
			v.draw(nil)
		}
		return 0, true
	case wmLButtonDown, wmMouseMove, wmLButtonUp:
		if fromTouch() {
			return 0, true
		}
		v.mouseEvent(msg, float64(loword(lp)), float64(hiword(lp)))
		return 0, true
	case wmCaptureChanged:
		if v.mouse.on {
			v.mouseEvent(wmLButtonUp, v.mouse.x, v.mouse.y)
		}
		return 0, true
	case wmXButtonDown:
		switch hiword(wp) {
		case 1:
			v.press(KeyBack, 0)
		case 2:
			v.press(KeyForward, 0)
		}
		return 1, true
	case wmXButtonUp:
		return 1, true
	case wmMouseWheel, wmMouseHWheel:
		v.wheelEvent(msg, wp, lp)
		return 0, true
	case wmPointerDown, wmPointerUpdate, wmPointerUp, wmPointerCapture:
		return 0, v.pointerEvent(msg, wp, lp)
	case wmTimer:
		switch wp {
		case timerWheel:
			v.endWheel()
		case timerPinch:
			v.endPinch()
		}
		return 0, true
	case wmKeyDown, wmSysKeyDown:
		if msg == wmSysKeyDown && wp == vkF4 {
			pPostMessage.Call(v.main, wmClose, 0, 0)
			return 0, true
		}
		if lp&(1<<30) != 0 {
			return 0, true // a repeat: the guest repeats keys itself (text: WM_CHAR repeats)
		}
		if msg == wmKeyDown && v.imeKey(wp, lp) {
			return 0, true // text, or the input method's: not for the device's keyboard (nor its release)
		}
		if code := linuxKey(lp); code != 0 {
			v.key(code, true)
		}
		return 0, true
	case wmKeyUp, wmSysKeyUp:
		if code := linuxKey(lp); code != 0 {
			v.key(code, false)
		}
		return 0, true
	case wmSysChar:
		return 0, true // no menu for Alt and a letter: the keys are the guest's
	case wmChar:
		v.imeChar(uint16(wp))
		return 0, true
	case wmIMESetContext: // the input method's own composition window not: the device's editor shows it
		r, _, _ := pDefWindowProc.Call(hwnd, uintptr(msg), wp, lp&^iscShowUIComposition)
		return r, true
	case wmIMEStartComposition:
		v.placeIME()
		return 0, true
	case wmIMEComposition:
		v.imeComposition(lp)
		return 0, true
	case wmIMEEndComposition:
		v.endComposition()
		return 0, true
	case wmKillFocus:
		v.releaseKeys()
		return 0, true
	}
	return 0, false
}

// fromTouch reports that the mouse message being handled was made of a
// touch or a pen, which come as pointers already.
func fromTouch() bool {
	x, _, _ := pGetMessageExtraInfo.Call()
	return x&0xffffff00 == 0xff515700
}

// keepAspect keeps the screen's aspect while the window is sized by its
// edge.
func (v *winView) keepAspect(edge uintptr, r *winRect) {
	w, h := float64(v.mode.Width), float64(v.mode.Height)
	if v.rot%2 == 1 {
		w, h = h, w
	}
	nc := v.frame()
	extraW, extraH := nc.w()+v.scale(toolW), nc.h()
	sw, sh := float64(r.w()-extraW), float64(r.h()-extraH)
	const (
		left, right, top, topLeft, topRight, bottom, bottomLeft, bottomRight = 1, 2, 3, 4, 5, 6, 7, 8
	)
	switch edge {
	case top, bottom:
		r.Right = r.Left + int32(sh*w/h+0.5) + extraW
	case topLeft, topRight:
		r.Top = r.Bottom - int32(sw*h/w+0.5) - extraH
	default:
		r.Bottom = r.Top + int32(sw*h/w+0.5) + extraH
	}
}

// turn shows the device turned so: the window takes the other aspect if
// that changes, keeping its size.
func (v *winView) turn(rot int) {
	rot &= 3
	if rot == v.rot {
		return
	}
	swap := (rot-v.rot)%2 != 0
	v.releaseFingers()
	v.rot = rot
	if swap {
		var c winRect
		pGetClientRect.Call(v.scr, uintptr(unsafe.Pointer(&c)))
		var wr winRect
		pGetWindowRect.Call(v.main, uintptr(unsafe.Pointer(&wr)))
		nc := v.frame()
		ww, wh := c.h()+nc.w()+v.scale(toolW), c.w()+nc.h()
		pSetWindowPos.Call(v.main, 0, 0, 0, uintptr(ww), uintptr(wh), swpNoMove|swpNoZOrder|swpNoActive)
	}
	v.layout()
	v.draw(nil)
}

// rotate turns the device a quarter left (+1) or right (-1).
func (v *winView) rotate(by int) {
	r := (v.rot + by + 4) % 4
	if v.o.OnRotate != nil {
		go v.o.OnRotate(r)
	}
	v.c.Rotate(r) // the screen tells the viewers, this one too (turn)
}

// press presses a hardware key and lets it go, after hold.
func (v *winView) press(code uint16, hold time.Duration) {
	v.c.Input(Event{Kind: KeyDown, Code: code})
	if hold == 0 {
		v.c.Input(Event{Kind: KeyUp, Code: code})
		return
	}
	time.AfterFunc(hold, func() { v.c.Input(Event{Kind: KeyUp, Code: code}) })
}

// shutdown ends the device at once, as pulling its battery, if the user
// says so.
func (v *winView) shutdown() {
	if v.o.OnShutdown == nil {
		return
	}
	const yesNo, warning, defaultNo, yes = 0x4, 0x30, 0x100, 6
	r, _, _ := pMessageBox.Call(v.main,
		uintptr(unsafe.Pointer(wstr("Shut down the device now?\n\nIt stops at once, as when its battery is pulled: what its apps have not saved is lost."))),
		uintptr(unsafe.Pointer(wstr("Shut Down"))), yesNo|warning|defaultNo)
	if r == yes {
		go v.o.OnShutdown()
	}
}

// Fingers.

func (v *winView) finger(owner uint64) int {
	for i, o := range v.owners {
		if o == owner {
			return i
		}
	}
	return -1
}

func (v *winView) takeFinger(owner uint64) int {
	if i := v.finger(owner); i >= 0 {
		return i
	}
	for i, o := range v.owners {
		if o == 0 {
			v.owners[i] = owner
			return i
		}
	}
	return -1
}

// touch sends a touch of the finger of owner at x, y in the screen's
// window (kept inside it), on the screen turned as the device is.
func (v *winView) touch(kind uint8, owner uint64, x, y float64) {
	slot := v.finger(owner)
	if kind == TouchDown {
		slot = v.takeFinger(owner)
	}
	if slot < 0 {
		return
	}
	if kind == TouchUp {
		v.owners[slot] = 0
	}
	var c winRect
	pGetClientRect.Call(v.scr, uintptr(unsafe.Pointer(&c)))
	if c.w() <= 0 || c.h() <= 0 {
		return
	}
	u := min(max(x/float64(c.w()), 0), 1)
	w := min(max(y/float64(c.h()), 0), 1)
	sx, sy := screenPoint(v.rot, u, w)
	v.c.Input(Event{Kind: kind, Slot: uint8(slot), X: int32(sx * float64(v.mode.Width-1)), Y: int32(sy * float64(v.mode.Height-1))})
}

func (v *winView) mouseEvent(msg uint32, x, y float64) {
	switch msg {
	case wmLButtonDown:
		v.endWheel()
		v.endPinch()
		pSetCapture.Call(v.scr)
		pSetFocus.Call(v.scr)
		v.mouse.on, v.mouse.x, v.mouse.y = true, x, y
		v.touch(TouchDown, ownMouse, x, y)
	case wmMouseMove:
		if v.mouse.on {
			v.mouse.x, v.mouse.y = x, y
			v.touch(TouchMove, ownMouse, x, y)
		}
	case wmLButtonUp:
		if v.mouse.on {
			v.mouse.on = false
			v.touch(TouchUp, ownMouse, x, y)
			if c, _, _ := pGetCapture.Call(); c == v.scr {
				pReleaseCapture.Call()
			}
		}
	}
}

// clientPoint is a point of the screen's window from one of the desktop.
func (v *winView) clientPoint(x, y int32) (float64, float64) {
	p := winPoint{x, y}
	pScreenToClient.Call(v.scr, uintptr(unsafe.Pointer(&p)))
	return float64(p.X), float64(p.Y)
}

func (v *winView) inside(x, y float64) bool {
	var c winRect
	pGetClientRect.Call(v.scr, uintptr(unsafe.Pointer(&c)))
	return x >= 0 && y >= 0 && x < float64(c.w()) && y < float64(c.h())
}

// wheelEvent: the wheel, or two fingers on a touchpad, drag a finger; with
// Ctrl (a touchpad's pinch, or Ctrl and the wheel) they pinch.
func (v *winView) wheelEvent(msg uint32, wp, lp uintptr) {
	if v.mouse.on {
		return
	}
	delta := float64(hiword(wp)) / 120
	x, y := v.clientPoint(loword(lp), hiword(lp))
	if uint16(wp)&0x8 != 0 { // MK_CONTROL
		if msg == wmMouseWheel {
			v.pinchBy(x, y, delta)
		}
		return
	}
	v.endPinch()
	if !v.wheel.on {
		if !v.inside(x, y) {
			return
		}
		v.wheel.on, v.wheel.x, v.wheel.y = true, x, y
		v.touch(TouchDown, ownWheel, x, y)
	}
	step := float64(v.scale(wheelPx))
	dx, dy := 0.0, delta*step // up: the page comes down
	if msg == wmMouseHWheel {
		dx, dy = -delta*step, 0 // right: the page goes left
	}
	if !v.inside(v.wheel.x+dx, v.wheel.y+dy) {
		// At the edge: lift the finger, and put it down again where the
		// pointer is.
		v.touch(TouchUp, ownWheel, v.wheel.x, v.wheel.y)
		v.wheel.x, v.wheel.y = x, y
		v.touch(TouchDown, ownWheel, x, y)
	}
	v.wheel.x += dx
	v.wheel.y += dy
	v.touch(TouchMove, ownWheel, v.wheel.x, v.wheel.y)
	pSetTimer.Call(v.scr, timerWheel, 120, 0)
}

func (v *winView) endWheel() {
	pKillTimer.Call(v.scr, timerWheel)
	if v.wheel.on {
		v.wheel.on = false
		v.touch(TouchUp, ownWheel, v.wheel.x, v.wheel.y)
	}
}

// pinchBy pinches around x, y: up (or a touchpad's spreading fingers)
// apart, down together.
func (v *winView) pinchBy(x, y, delta float64) {
	v.endWheel()
	fingers := func(kind uint8) {
		d := float64(v.scale(pinchGap)) * v.pinch.scale / 2
		v.touch(kind, ownPinch, v.pinch.x-d, v.pinch.y)
		v.touch(kind, ownPinch+1, v.pinch.x+d, v.pinch.y)
	}
	if !v.pinch.on {
		if !v.inside(x, y) {
			return
		}
		v.pinch.on, v.pinch.x, v.pinch.y, v.pinch.scale = true, x, y, 1
		fingers(TouchDown)
	}
	v.pinch.scale = min(max(v.pinch.scale*(1+delta/8), 0.1), 8)
	fingers(TouchMove)
	pSetTimer.Call(v.scr, timerPinch, 200, 0)
}

func (v *winView) endPinch() {
	pKillTimer.Call(v.scr, timerPinch)
	if v.pinch.on {
		v.pinch.on = false
		d := float64(v.scale(pinchGap)) * v.pinch.scale / 2
		v.touch(TouchUp, ownPinch, v.pinch.x-d, v.pinch.y)
		v.touch(TouchUp, ownPinch+1, v.pinch.x+d, v.pinch.y)
	}
}

// pointerEvent is a finger (or a pen) on a touch screen: one of the
// screen's. Mice and touchpads are left to their mouse messages.
func (v *winView) pointerEvent(msg uint32, wp, lp uintptr) bool {
	id := uint32(uint16(wp))
	var t uint32
	if r, _, _ := pGetPointerType.Call(uintptr(id), uintptr(unsafe.Pointer(&t))); r == 0 || (t != ptTouch && t != ptPen) {
		return false
	}
	owner := uint64(id) + 1
	x, y := v.clientPoint(loword(lp), hiword(lp))
	const inContact = 0x4 // POINTER_MESSAGE_FLAG_INCONTACT
	switch msg {
	case wmPointerDown:
		v.endWheel()
		v.endPinch()
		pSetFocus.Call(v.scr)
		v.touch(TouchDown, owner, x, y)
	case wmPointerUpdate:
		if uint32(wp>>16)&inContact != 0 && v.finger(owner) >= 0 {
			v.touch(TouchMove, owner, x, y)
		}
	case wmPointerUp, wmPointerCapture:
		if v.finger(owner) >= 0 {
			v.touch(TouchUp, owner, x, y)
		}
	}
	return true
}

// releaseFingers lifts every finger (the window lost them, or turns).
func (v *winView) releaseFingers() {
	v.endWheel()
	v.endPinch()
	v.mouse.on = false
	for i, o := range v.owners {
		if o != 0 {
			v.owners[i] = 0
			v.c.Input(Event{Kind: TouchUp, Slot: uint8(i)})
		}
	}
}

func (v *winView) key(code uint16, down bool) {
	if down == v.keys[code] {
		return // an up without its down (a shortcut's key), or a down again
	}
	kind := uint8(KeyUp)
	if down {
		kind = KeyDown
		v.keys[code] = true
	} else {
		delete(v.keys, code)
	}
	v.c.Input(Event{Kind: kind, Code: code})
}

// releaseKeys lets go of the keys that are down: the window lost the
// keyboard.
func (v *winView) releaseKeys() {
	for code := range v.keys {
		v.c.Input(Event{Kind: KeyUp, Code: code})
	}
	v.keys = map[uint16]bool{}
}

func (v *winView) releaseAll() {
	if v.c == nil {
		return
	}
	v.releaseKeys()
	v.releaseFingers()
}

// linuxKey is Linux's KEY_* of a key message's scan code (lParam), or 0.
// Linux's codes are the scan codes of set 1 for the keys that have no
// prefix; those with E0 are in extendedKeys.
func linuxKey(lp uintptr) uint16 {
	sc := uint16(lp>>16) & 0xff
	if lp&(1<<24) != 0 {
		return extendedKeys[sc]
	}
	switch {
	case sc == 0x45:
		return 119 // Pause (NumLock comes with E0)
	case sc >= 1 && sc <= 0x58:
		return sc
	}
	return otherKeys[sc]
}

var extendedKeys = map[uint16]uint16{
	0x1c: 96,  // keypad enter
	0x1d: 97,  // right ctrl
	0x35: 98,  // keypad /
	0x37: 99,  // print screen: sysrq
	0x38: 100, // right alt
	0x45: 69,  // num lock
	0x47: 102, // home
	0x48: 103, // up
	0x49: 104, // page up
	0x4b: 105, // left
	0x4d: 106, // right
	0x4f: 107, // end
	0x50: 108, // down
	0x51: 109, // page down
	0x52: 110, // insert
	0x53: 111, // delete
	0x5b: 125, // left meta
	0x5c: 126, // right meta
	0x5d: 127, // menu: compose
}

// otherKeys are those of Japanese and other keyboards.
var otherKeys = map[uint16]uint16{
	0x70: 93,  // katakana/hiragana
	0x73: 89,  // ro
	0x79: 92,  // henkan
	0x7b: 94,  // muhenkan
	0x7d: 124, // yen
}

// lparamAt is what a message's lParam points to: the system's memory.
func lparamAt[T any](lp uintptr) *T { return (*T)(*(*unsafe.Pointer)(unsafe.Pointer(&lp))) }
