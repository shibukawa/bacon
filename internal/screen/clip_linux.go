//go:build linux && (amd64 || arm64)

package screen

import "unsafe"

// X's clipboard (the CLIPBOARD selection, which Xwayland shares with the
// Wayland desktop's), for the device's (ime_linux.go). Its text is asked
// for (ConvertSelection) and comes as a property of the window; the window
// owns it to have the device's, and gives it to whoever asks.

type xclip struct {
	x   *xcb
	win uint32

	text    string // the window's, while it owns the clipboard
	owns    bool
	asking  bool
	onText  func(string) // the text of the clipboard's owner came
	onError func(string) // what went wrong, for the log
}

// clipTargets are what the window gives its text as.
var clipTargets = []string{"UTF8_STRING", "text/plain;charset=utf-8", "STRING", "TEXT", "text/plain"}

// set makes the window the clipboard's owner, with text s.
func (c *xclip) set(s string, time uint32) {
	c.text, c.owns = s, true
	c.x.setSelOwner(c.x.conn, c.win, c.x.atom("CLIPBOARD"), time)
	c.x.flush(c.x.conn)
}

// ask asks the clipboard's owner for its text, which onText gets, unless
// the window is the owner.
func (c *xclip) ask(time uint32) {
	if c.owns || c.asking {
		return
	}
	c.asking = true
	c.x.convertSel(c.x.conn, c.win, c.x.atom("CLIPBOARD"), c.x.atom("UTF8_STRING"), c.x.atom("BACON_CLIPBOARD"), time)
	c.x.flush(c.x.conn)
}

// handle handles the selections' events; false for others.
func (c *xclip) handle(typ uint8, b []byte) bool {
	switch typ {
	case xSelClear: // another took the clipboard
		if le.Uint32(b[8:]) == c.win && le.Uint32(b[12:]) == c.x.atom("CLIPBOARD") {
			c.owns, c.text = false, ""
		}
	case xSelRequest:
		c.request(b)
	case xSelNotify:
		if le.Uint32(b[8:]) != c.win || le.Uint32(b[12:]) != c.x.atom("CLIPBOARD") {
			return true
		}
		c.asking = false
		prop := le.Uint32(b[20:])
		if prop == 0 {
			return true // no owner, or no text
		}
		typ, data, ok := c.x.property(c.win, prop, true)
		switch {
		case !ok:
		case typ == c.x.atom("INCR"):
			if c.onError != nil {
				c.onError("the computer's clipboard is too large (INCR): not given to the device")
			}
		case c.onText != nil:
			c.onText(string(data))
		}
	default:
		return false
	}
	return true
}

// request gives the window's text to a client that asked for it.
func (c *xclip) request(b []byte) {
	time, requestor, sel, target, prop := le.Uint32(b[4:]), le.Uint32(b[12:]), le.Uint32(b[16:]), le.Uint32(b[20:]), le.Uint32(b[24:])
	if prop == 0 {
		prop = target // an obsolete client
	}
	ok := false
	if c.owns && sel == c.x.atom("CLIPBOARD") {
		if target == c.x.atom("TARGETS") {
			ts := []uint32{c.x.atom("TARGETS")}
			for _, t := range clipTargets {
				ts = append(ts, c.x.atom(t))
			}
			c.x.setProp(requestor, prop, atomAtom, 32, unsafe.Pointer(&ts[0]), len(ts))
			ok = true
		}
		for _, t := range clipTargets {
			if target == c.x.atom(t) {
				typ := c.x.atom("UTF8_STRING")
				if t != "STRING" && t != "TEXT" && t != "UTF8_STRING" {
					typ = target
				}
				data := []byte(c.text)
				var p unsafe.Pointer
				if len(data) > 0 {
					p = unsafe.Pointer(&data[0])
				}
				c.x.setProp(requestor, prop, typ, 8, p, len(data))
				ok = true
				break
			}
		}
	}
	if !ok {
		prop = 0 // refused
	}
	// SelectionNotify: time, requestor, selection, target, property.
	var e [32]byte
	e[0] = xSelNotify
	le.PutUint32(e[4:], time)
	le.PutUint32(e[8:], requestor)
	le.PutUint32(e[12:], sel)
	le.PutUint32(e[16:], target)
	le.PutUint32(e[20:], prop)
	c.x.sendEvent(c.x.conn, 0, requestor, 0, &e[0])
	c.x.flush(c.x.conn)
}
