//go:build linux && (amd64 || arm64)

package screen

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unsafe"

	"github.com/ebitengine/purego"
)

// X11 through libxcb, which Vulkan's surface wants (VK_KHR_xcb_surface):
// on X11 and, through Xwayland, on Wayland. XInput 2 (libxcb-xinput), where
// there is one, brings what the core protocol does not: smooth scrolling,
// the touchpad's pinches (XI 2.4) and touch screens.

// Core events (the response type, without the bit of SendEvent).
const (
	xKeyPress      = 2
	xKeyRelease    = 3
	xButtonPress   = 4
	xButtonRelease = 5
	xMotionNotify  = 6
	xLeaveNotify   = 8
	xFocusIn       = 9
	xFocusOut      = 10
	xExpose        = 12
	xConfigure     = 22
	xSelClear      = 29
	xSelRequest    = 30
	xSelNotify     = 31
	xClientMessage = 33
	xMappingNotify = 34
	xGenericEvent  = 35
)

// Their masks, and state bits.
const (
	xmKeyPress      = 1 << 0
	xmKeyRelease    = 1 << 1
	xmButtonPress   = 1 << 2
	xmButtonRelease = 1 << 3
	xmLeave         = 1 << 5
	xmPointerMotion = 1 << 6
	xmExposure      = 1 << 15
	xmStructure     = 1 << 17
	xmFocus         = 1 << 21

	xShift   = 1 << 0
	xControl = 1 << 2
	xMod1    = 1 << 3 // Alt
	xMod4    = 1 << 6 // Super
	xAlt     = 1 << 3
	xSuper   = 1 << 6
	xButton1 = 1 << 8
)

// XInput 2's events.
const (
	xiButtonPress   = 4
	xiButtonRelease = 5
	xiMotion        = 6
	xiEnter         = 7
	xiLeave         = 8
	xiTouchBegin    = 18
	xiTouchUpdate   = 19
	xiTouchEnd      = 20
	xiPinchBegin    = 27
	xiPinchUpdate   = 28
	xiPinchEnd      = 29
	xiSwipeBegin    = 30
	xiSwipeUpdate   = 31
	xiSwipeEnd      = 32

	xiAllMasterDevices = 1
	xiPointerEmulated  = 1 << 16
	xiGestureCancelled = 1
	xiScrollClass      = 3
	xiScrollVertical   = 1
)

type xcb struct {
	conn   uintptr
	screen uintptr // xcb_screen_t
	root   uint32
	visual uint32
	rootW  int
	rootH  int

	connect       func(name *byte, screen *int32) uintptr
	hasError      func(c uintptr) int32
	disconnect    func(c uintptr)
	getSetup      func(c uintptr) uintptr
	fileDesc      func(c uintptr) int32
	generateID    func(c uintptr) uint32
	createWin     func(c uintptr, depth uint8, wid, parent uint32, x, y int16, w, h, border, class uint16, visual, mask uint32, values unsafe.Pointer) uint32
	destroyWindow func(c uintptr, w uint32) uint32
	mapWindow     func(c uintptr, w uint32) uint32
	configure     func(c uintptr, w uint32, mask uint16, values unsafe.Pointer) uint32
	changeProp    func(c uintptr, mode uint8, w, prop, typ uint32, format uint8, n uint32, data unsafe.Pointer) uint32
	internAtom    func(c uintptr, onlyIfExists uint8, n uint16, name *byte) uint32
	internReply   func(c uintptr, cookie uint32, e unsafe.Pointer) uintptr
	getProp       func(c uintptr, del uint8, w, prop, typ, off, n uint32) uint32
	getPropReply  func(c uintptr, cookie uint32, e unsafe.Pointer) uintptr
	propValue     func(reply uintptr) uintptr
	propLength    func(reply uintptr) int32
	flush         func(c uintptr) int32
	pollEvent     func(c uintptr) uintptr
	extensionData func(c uintptr, ext uintptr) uintptr
	getImage      func(c uintptr, format uint8, d uint32, x, y int16, w, h uint16, planes uint32) uint32
	getImageReply func(c uintptr, cookie uint32, e unsafe.Pointer) uintptr
	imageData     func(reply uintptr) uintptr
	imageLength   func(reply uintptr) int32
	free          func(p uintptr)

	// Selections (clip_linux.go), keys (keysym_linux.go), the window's
	// place (ime_linux.go).
	setSelOwner    func(c uintptr, owner, selection, time uint32) uint32
	convertSel     func(c uintptr, requestor, selection, target, property, time uint32) uint32
	sendEvent      func(c uintptr, propagate uint8, dest, mask uint32, event *byte) uint32
	getKeymap      func(c uintptr, first, count uint8) uint32
	getKeymapReply func(c uintptr, cookie uint32, e unsafe.Pointer) uintptr
	translate      func(c uintptr, src, dst uint32, x, y int16) uint32
	translateReply func(c uintptr, cookie uint32, e unsafe.Pointer) uintptr
	minKey, maxKey uint8

	// XInput 2, opcode 0 if there is none.
	xiOpcode     uint8
	xiMinor      int // 2.x
	xiQueryVer   func(c uintptr, major, minor uint16) uint32
	xiQueryReply func(c uintptr, cookie uint32, e unsafe.Pointer) uintptr
	xiSelect     func(c uintptr, w uint32, n uint16, masks unsafe.Pointer) uint32
	xiQueryDev   func(c uintptr, dev uint16) uint32
	xiDevReply   func(c uintptr, cookie uint32, e unsafe.Pointer) uintptr

	atoms map[string]uint32
}

func dlopenAny(names ...string) (uintptr, error) {
	var err error
	for _, n := range names {
		var h uintptr
		if h, err = purego.Dlopen(n, purego.RTLD_NOW|purego.RTLD_GLOBAL); err == nil {
			return h, nil
		}
	}
	return 0, err
}

func register(lib uintptr, fns map[string]any) error {
	for name, fn := range fns {
		sym, err := purego.Dlsym(lib, name)
		if err != nil {
			return err
		}
		purego.RegisterFunc(fn, sym)
	}
	return nil
}

// openX connects to the display of $DISPLAY.
func openX() (*xcb, error) {
	if os.Getenv("DISPLAY") == "" {
		return nil, errors.New("no X display: DISPLAY is not set (the viewer is an X11 client, as with Xwayland on Wayland)")
	}
	lib, err := dlopenAny("libxcb.so.1", "libxcb.so")
	if err != nil {
		return nil, fmt.Errorf("no libxcb (%w): install libxcb1", err)
	}
	libc, err := dlopenAny("libc.so.6", "libc.so")
	if err != nil {
		return nil, err
	}
	x := &xcb{atoms: map[string]uint32{}}
	if err := register(libc, map[string]any{"free": &x.free}); err != nil {
		return nil, err
	}
	if err := register(lib, map[string]any{
		"xcb_connect": &x.connect, "xcb_connection_has_error": &x.hasError, "xcb_disconnect": &x.disconnect,
		"xcb_get_setup": &x.getSetup, "xcb_get_file_descriptor": &x.fileDesc, "xcb_generate_id": &x.generateID,
		"xcb_create_window": &x.createWin, "xcb_destroy_window": &x.destroyWindow, "xcb_map_window": &x.mapWindow,
		"xcb_configure_window": &x.configure, "xcb_change_property": &x.changeProp,
		"xcb_intern_atom": &x.internAtom, "xcb_intern_atom_reply": &x.internReply,
		"xcb_get_property": &x.getProp, "xcb_get_property_reply": &x.getPropReply,
		"xcb_get_property_value": &x.propValue, "xcb_get_property_value_length": &x.propLength,
		"xcb_flush": &x.flush, "xcb_poll_for_event": &x.pollEvent, "xcb_get_extension_data": &x.extensionData,
		"xcb_get_image": &x.getImage, "xcb_get_image_reply": &x.getImageReply,
		"xcb_get_image_data": &x.imageData, "xcb_get_image_data_length": &x.imageLength,
		"xcb_set_selection_owner": &x.setSelOwner, "xcb_convert_selection": &x.convertSel, "xcb_send_event": &x.sendEvent,
		"xcb_get_keyboard_mapping": &x.getKeymap, "xcb_get_keyboard_mapping_reply": &x.getKeymapReply,
		"xcb_translate_coordinates": &x.translate, "xcb_translate_coordinates_reply": &x.translateReply,
	}); err != nil {
		return nil, fmt.Errorf("libxcb: %w", err)
	}
	var scr int32
	x.conn = x.connect(nil, &scr)
	if x.conn == 0 || x.hasError(x.conn) != 0 {
		if x.conn != 0 {
			x.disconnect(x.conn)
		}
		return nil, fmt.Errorf("cannot open the X display %s", os.Getenv("DISPLAY"))
	}
	if err := x.findScreen(int(scr)); err != nil {
		x.disconnect(x.conn)
		return nil, err
	}
	x.openXInput()
	return x, nil
}

// findScreen finds screen n in the setup that the server sent.
func (x *xcb) findScreen(n int) error {
	setup := x.getSetup(x.conn)
	if setup == 0 {
		return errors.New("x11: no setup")
	}
	hdr := unsafe.Slice((*byte)(ptrOf(setup)), 40)
	x.minKey, x.maxKey = hdr[34], hdr[35]
	vendorLen, roots, formats := int(le.Uint16(hdr[24:])), int(hdr[28]), int(hdr[29])
	p := setup + 40 + uintptr((vendorLen+3)&^3) + uintptr(8*formats)
	if n >= roots {
		n = 0
	}
	for i := 0; ; i++ {
		s := unsafe.Slice((*byte)(ptrOf(p)), 40)
		if i == n {
			x.screen, x.root, x.visual = p, le.Uint32(s[0:]), le.Uint32(s[32:])
			x.rootW, x.rootH = int(le.Uint16(s[20:])), int(le.Uint16(s[22:]))
			return nil
		}
		depths := int(s[39])
		p += 40
		for range depths {
			d := unsafe.Slice((*byte)(ptrOf(p)), 8)
			p += 8 + 24*uintptr(le.Uint16(d[2:]))
		}
	}
}

// openXInput finds XInput 2 (2.4 if the server has it, with gestures).
func (x *xcb) openXInput() {
	lib, err := dlopenAny("libxcb-xinput.so.0", "libxcb-xinput.so")
	if err != nil {
		return
	}
	if register(lib, map[string]any{
		"xcb_input_xi_query_version": &x.xiQueryVer, "xcb_input_xi_query_version_reply": &x.xiQueryReply,
		"xcb_input_xi_select_events": &x.xiSelect, "xcb_input_xi_query_device": &x.xiQueryDev,
		"xcb_input_xi_query_device_reply": &x.xiDevReply,
	}) != nil {
		return
	}
	ext, err := purego.Dlsym(lib, "xcb_input_id")
	if err != nil {
		return
	}
	d := x.extensionData(x.conn, ext) // xcb_query_extension_reply_t, xcb's own
	if d == 0 {
		return
	}
	b := unsafe.Slice((*byte)(ptrOf(d)), 12)
	if b[8] == 0 { // present
		return
	}
	rep := x.xiQueryReply(x.conn, x.xiQueryVer(x.conn, 2, 4), nil)
	if rep == 0 {
		return
	}
	v := unsafe.Slice((*byte)(ptrOf(rep)), 12)
	major, minor := le.Uint16(v[8:]), le.Uint16(v[10:])
	x.free(rep)
	if major < 2 {
		return
	}
	x.xiOpcode, x.xiMinor = b[9], int(minor)
	if major > 2 {
		x.xiMinor = 4
	}
}

func (x *xcb) atom(name string) uint32 {
	if a, ok := x.atoms[name]; ok {
		return a
	}
	b := append([]byte(name), 0)
	rep := x.internReply(x.conn, x.internAtom(x.conn, 0, uint16(len(name)), &b[0]), nil)
	if rep == 0 {
		return 0
	}
	a := le.Uint32(unsafe.Slice((*byte)(ptrOf(rep)), 12)[8:])
	x.free(rep)
	x.atoms[name] = a
	return a
}

const (
	atomAtom     = 4
	atomCardinal = 6
	atomString   = 31
	atomWMName   = 39
	atomWMHints  = 35
	atomWMClass  = 67
	atomWMSize   = 41 // WM_NORMAL_HINTS's type: WM_SIZE_HINTS
	atomWMNormal = 40
)

func (x *xcb) setProp(w, prop, typ uint32, format uint8, data unsafe.Pointer, n int) {
	x.changeProp(x.conn, 0 /* replace */, w, prop, typ, format, uint32(n), data)
}

func (x *xcb) setString(w, prop, typ uint32, s string) {
	if s == "" {
		return
	}
	b := []byte(s)
	x.setProp(w, prop, typ, 8, unsafe.Pointer(&b[0]), len(b))
}

// createWindow makes the viewer's window, of w x h, and shows it.
func (x *xcb) createWindow(title string, w, h, minW, minH int) uint32 {
	win := x.generateID(x.conn)
	mask := uint32(xmKeyPress | xmKeyRelease | xmExposure | xmStructure | xmFocus)
	if x.xiOpcode == 0 {
		mask |= xmButtonPress | xmButtonRelease | xmPointerMotion | xmLeave
	}
	values := []uint32{0 /* black */, mask}
	const backPixel, eventMask = 1 << 1, 1 << 11
	x.createWin(x.conn, 0, win, x.root, 0, 0, uint16(w), uint16(h), 0, 1 /* InputOutput */, x.visual, backPixel|eventMask, unsafe.Pointer(&values[0]))
	x.setString(win, atomWMName, atomString, title)
	x.setString(win, x.atom("_NET_WM_NAME"), x.atom("UTF8_STRING"), title)
	x.setString(win, atomWMClass, atomString, "bacon\x00bacon\x00")
	protos := []uint32{x.atom("WM_DELETE_WINDOW")}
	x.setProp(win, x.atom("WM_PROTOCOLS"), atomAtom, 32, unsafe.Pointer(&protos[0]), 1)
	pid := []uint32{uint32(os.Getpid())}
	x.setProp(win, x.atom("_NET_WM_PID"), atomCardinal, 32, unsafe.Pointer(&pid[0]), 1)
	x.setMinSize(win, minW, minH)
	if x.xiOpcode != 0 {
		x.selectXInput(win)
	}
	x.mapWindow(x.conn, win)
	x.flush(x.conn)
	return win
}

// setMinSize sets WM_NORMAL_HINTS: the smallest the window may be.
func (x *xcb) setMinSize(win uint32, w, h int) { x.setSizeHints(win, w, h, 0, 0, 0) }

// setSizeHints sets WM_NORMAL_HINTS: the smallest the window may be and,
// if aw and ah are not 0, its aspect less base pixels of width (the
// toolbar's; ICCCM subtracts the base size before the aspect applies), so
// that resizing keeps the screen's aspect, as macOS's window does.
func (x *xcb) setSizeHints(win uint32, w, h, aw, ah, base int) {
	const minSize, aspect, baseSize = 1 << 4, 1 << 7, 1 << 8
	hints := make([]uint32, 18) // flags, x, y, w, h, min, max, inc, min aspect, max aspect, base, gravity
	hints[0] = minSize
	hints[5], hints[6] = uint32(w), uint32(h)
	if aw > 0 && ah > 0 {
		hints[0] |= aspect | baseSize
		hints[11], hints[12], hints[13], hints[14] = uint32(aw), uint32(ah), uint32(aw), uint32(ah)
		hints[15] = uint32(base)
	}
	x.setProp(win, atomWMNormal, atomWMSize, 32, unsafe.Pointer(&hints[0]), len(hints))
}

// resize asks for the window to be w x h.
func (x *xcb) resize(win uint32, w, h int) {
	values := []uint32{uint32(w), uint32(h)}
	x.configure(x.conn, win, 1<<2|1<<3, unsafe.Pointer(&values[0]))
	x.flush(x.conn)
}

// selectXInput asks for the pointer's events of XInput 2 rather than the
// core ones: they carry the scroll valuators. With 2.2 touches, with 2.4
// the touchpad's gestures.
func (x *xcb) selectXInput(win uint32) {
	var m [2]uint32
	set := func(evs ...int) {
		for _, e := range evs {
			m[e/32] |= 1 << (e % 32)
		}
	}
	set(xiButtonPress, xiButtonRelease, xiMotion, xiEnter, xiLeave)
	if x.xiMinor >= 2 {
		set(xiTouchBegin, xiTouchUpdate, xiTouchEnd)
	}
	if x.xiMinor >= 4 {
		set(xiPinchBegin, xiPinchUpdate, xiPinchEnd, xiSwipeBegin, xiSwipeUpdate, xiSwipeEnd)
	}
	// xcb_input_event_mask_t: deviceid, mask_len (in 4 bytes), the mask.
	b := make([]uint32, 3)
	b[0] = xiAllMasterDevices | 2<<16
	b[1], b[2] = m[0], m[1]
	x.xiSelect(x.conn, win, 1, unsafe.Pointer(&b[0]))
}

// scrollClass is a valuator of a device that scrolls.
type scrollClass struct {
	vertical  bool
	increment float64
}

// scrollClasses returns the scroll valuators of each device, by device
// and valuator number.
func (x *xcb) scrollClasses() map[uint16]map[uint16]scrollClass {
	out := map[uint16]map[uint16]scrollClass{}
	if x.xiOpcode == 0 {
		return out
	}
	rep := x.xiDevReply(x.conn, x.xiQueryDev(x.conn, 0 /* all */), nil)
	if rep == 0 {
		return out
	}
	defer x.free(rep)
	hdr := unsafe.Slice((*byte)(ptrOf(rep)), 32)
	b := unsafe.Slice((*byte)(ptrOf(rep)), 32+4*int(le.Uint32(hdr[4:])))
	return parseScrollClasses(b)
}

// parseScrollClasses reads a reply of XIQueryDevice.
func parseScrollClasses(b []byte) map[uint16]map[uint16]scrollClass {
	out := map[uint16]map[uint16]scrollClass{}
	if len(b) < 32 {
		return out
	}
	n := int(le.Uint16(b[8:]))
	p := b[32:]
	for range n {
		if len(p) < 12 {
			break
		}
		dev, classes, nameLen := le.Uint16(p), int(le.Uint16(p[6:])), int(le.Uint16(p[8:]))
		p = p[min(len(p), 12+(nameLen+3)&^3):]
		for range classes {
			if len(p) < 4 {
				return out
			}
			typ, size := le.Uint16(p), 4*int(le.Uint16(p[2:]))
			if size < 4 || size > len(p) {
				return out
			}
			if typ == xiScrollClass && size >= 24 {
				num := le.Uint16(p[6:])
				inc := float64(int32(le.Uint32(p[16:]))) + float64(le.Uint32(p[20:]))/(1<<32)
				if inc == 0 {
					inc = 1
				}
				if out[dev] == nil {
					out[dev] = map[uint16]scrollClass{}
				}
				out[dev][num] = scrollClass{vertical: le.Uint16(p[8:]) == xiScrollVertical, increment: inc}
			}
			p = p[size:]
		}
	}
	return out
}

// dpiScale is how large the desktop draws, from Xft.dpi (96: 1).
func (x *xcb) dpiScale() float64 {
	const resourceManager = 23
	rep := x.getPropReply(x.conn, x.getProp(x.conn, 0, x.root, resourceManager, atomString, 0, 1<<16), nil)
	if rep == 0 {
		return 1
	}
	defer x.free(rep)
	n := int(x.propLength(rep))
	if n <= 0 {
		return 1
	}
	return parseDPIScale(string(unsafe.Slice((*byte)(ptrOf(x.propValue(rep))), n)))
}

func parseDPIScale(resources string) float64 {
	for _, l := range strings.Split(resources, "\n") {
		k, v, ok := strings.Cut(l, ":")
		if !ok || strings.TrimSpace(k) != "Xft.dpi" {
			continue
		}
		dpi, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil || dpi < 48 || dpi > 480 {
			return 1
		}
		s := float64(int(dpi/96*4+0.5)) / 4 // quarters
		return max(s, 1)
	}
	return 1
}

// event is an event of the server, which the caller frees (x.free).
func (x *xcb) event() (uintptr, []byte) {
	e := x.pollEvent(x.conn)
	if e == 0 {
		return 0, nil
	}
	n := 32
	if hdr := unsafe.Slice((*byte)(ptrOf(e)), 32); hdr[0]&0x7f == xGenericEvent {
		// The data after the first 32 bytes, which xcb puts after a
		// field of its own (full_sequence).
		n = 36 + 4*int(le.Uint32(hdr[4:]))
	}
	return e, unsafe.Slice((*byte)(ptrOf(e)), n)
}

// windowImage is the window's pixels (BGRX, w*h*4), for tests.
func (x *xcb) windowImage(win uint32, w, h int) []byte {
	const zPixmap = 2
	rep := x.getImageReply(x.conn, x.getImage(x.conn, zPixmap, win, 0, 0, uint16(w), uint16(h), ^uint32(0)), nil)
	if rep == 0 {
		return nil
	}
	defer x.free(rep)
	n := int(x.imageLength(rep))
	return append([]byte(nil), unsafe.Slice((*byte)(ptrOf(x.imageData(rep))), n)...)
}

// property reads a property of w as it is: its type and its bytes. del
// deletes it once read.
func (x *xcb) property(w, prop uint32, del bool) (typ uint32, data []byte, ok bool) {
	d := uint8(0)
	if del {
		d = 1
	}
	rep := x.getPropReply(x.conn, x.getProp(x.conn, d, w, prop, 0 /* AnyPropertyType */, 0, 1<<22), nil)
	if rep == 0 {
		return 0, nil, false
	}
	defer x.free(rep)
	typ = le.Uint32(unsafe.Slice((*byte)(ptrOf(rep)), 12)[8:])
	if n := int(x.propLength(rep)); n > 0 {
		data = append([]byte(nil), unsafe.Slice((*byte)(ptrOf(x.propValue(rep))), n)...)
	}
	return typ, data, true
}

// keymap is the keyboard's mapping: the keysyms of each key code, per of
// them each, from minKey on.
func (x *xcb) keymap() (syms []uint32, per int) {
	if x.maxKey < x.minKey || x.minKey == 0 {
		return nil, 0
	}
	rep := x.getKeymapReply(x.conn, x.getKeymap(x.conn, x.minKey, x.maxKey-x.minKey+1), nil)
	if rep == 0 {
		return nil, 0
	}
	defer x.free(rep)
	hdr := unsafe.Slice((*byte)(ptrOf(rep)), 32)
	per, n := int(hdr[1]), int(le.Uint32(hdr[4:]))
	b := unsafe.Slice((*byte)(ptrOf(rep+32)), 4*n)
	syms = make([]uint32, n)
	for i := range syms {
		syms[i] = le.Uint32(b[4*i:])
	}
	return syms, per
}

// rootPoint is where x, y of w are on the root window.
func (x *xcb) rootPoint(w uint32, px, py int) (int, int, bool) {
	rep := x.translateReply(x.conn, x.translate(x.conn, w, x.root, int16(px), int16(py)), nil)
	if rep == 0 {
		return 0, 0, false
	}
	defer x.free(rep)
	b := unsafe.Slice((*byte)(ptrOf(rep)), 16)
	return int(int16(le.Uint16(b[12:]))), int(int16(le.Uint16(b[14:]))), true
}

func (x *xcb) close() {
	if x.conn != 0 {
		x.disconnect(x.conn)
		x.conn = 0
	}
}
