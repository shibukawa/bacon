//go:build linux && (amd64 || arm64)

package screen

// The viewer's side of the device's input method (ime.go), on Linux: while
// the device has an editor, keys go to IBus (ibus_linux.go: IBus, or Fcitx 5
// through IBus's portal), whose text goes to the input method in the device:
// what it composes (its preedit) as it is composed, then what it commits.
// Keys that IBus does not take go to the device's keyboard as they are, as
// do all keys while there is no editor (games). Without IBus, keys go to the
// keyboard as before. The clipboards follow each other (clip_linux.go): X's
// goes to the device when the window gets the focus or the device's editor
// changes, the device's comes to X when it changes.

import (
	"encoding/binary"
	"math"
	"strings"
	"unicode/utf16"

	"github.com/godbus/dbus/v5"
)

// imeState is what the viewer knows of the device's editor and of IBus.
type imeState struct {
	ic      *ibus // nil without IBus
	signals chan *dbus.Signal
	keymap  *keymap

	focus   bool       // the device has an editor
	cursor  [4]float32 // where its cursor is, in pixels of the screen (as turned)
	marked  string     // what IBus composes
	unfocus bool       // the window does not have the keyboard
	icFocus bool       // the input context has the focus (FocusIn)
	took    map[uint8]bool
	time    uint32 // of the last event of the user's, for the clipboard

	clip     xclip
	clipText string // the clipboards' text, last given either way
}

// imeLog writes what happens to the viewer's log (imeLogTo).
func (v *view) imeLog(text, f string, a ...any) { imeLogTo(v.o.Log, text, f, a...) }

// startIME starts what the input method needs: the clipboard, the keyboard's
// mapping, and IBus, which comes later (it may take a while).
func (v *view) startIME() {
	v.ime.took = map[uint8]bool{}
	v.ime.clip = xclip{x: v.x, win: v.win,
		onText:  v.hostClip,
		onError: func(s string) { v.imeLog("", "%s", s) }}
	v.loadKeymap()
	v.ime.signals = make(chan *dbus.Signal, 64)
	go func() {
		ic, err := openIBus(v.ime.signals)
		if err != nil {
			close(v.ime.signals)
		}
		if !v.post(func() { v.ibusReady(ic, err) }) && ic != nil {
			ic.close()
		}
	}()
	go func() {
		for s := range v.ime.signals {
			if !v.post(s) {
				return
			}
		}
	}()
}

func (v *view) stopIME() {
	if v.ime.ic != nil {
		v.ime.ic.close() // its signals end with it
		v.ime.ic = nil
	}
}

func (v *view) loadKeymap() {
	syms, per := v.x.keymap()
	v.ime.keymap = &keymap{min: v.x.minKey, per: per, syms: syms}
}

func (v *view) ibusReady(ic *ibus, err error) {
	if err != nil {
		v.imeLog("", "no input method: keys go to the device's keyboard (%v)", err)
		return
	}
	if v.done {
		ic.close()
		return
	}
	v.ime.ic = ic
	v.imeLog("", "the input method: IBus, through %s", ic.via)
	v.icFocus()
}

// icFocus gives the input context the focus while the device has an editor
// and the window the keyboard, and takes it otherwise.
func (v *view) icFocus() {
	want := v.ime.focus && !v.ime.unfocus
	if v.ime.ic == nil || want == v.ime.icFocus {
		return
	}
	v.ime.icFocus = want
	if want {
		v.ime.ic.call("FocusIn")
		v.imeCursor()
	} else {
		v.ime.ic.call("Reset")
		v.ime.ic.call("FocusOut")
	}
}

// windowFocus is the window getting (or losing) the keyboard.
func (v *view) windowFocus(in bool) {
	v.ime.unfocus = !in
	v.icFocus()
	if in {
		v.ime.clip.ask(v.ime.time)
	}
}

// imeKey offers a key (an X key code) to IBus while the device has an
// editor. It reports whether IBus took it: then it does not go to the
// device's keyboard, nor its release.
func (v *view) imeKey(code uint8, down bool, state uint32) bool {
	if !down {
		if !v.ime.took[code] {
			return false
		}
		delete(v.ime.took, code)
		if v.ime.ic != nil {
			v.ime.ic.key(v.ime.keymap.keysym(code, state), uint32(code)-8, state, true)
		}
		return true
	}
	if v.ime.ic == nil || !v.ime.icFocus {
		return false
	}
	sym := v.ime.keymap.keysym(code, state)
	took, err := v.ime.ic.key(sym, uint32(code)-8, state, false)
	if err != nil {
		v.imeLog("", "a key: IBus did not answer (%v)", err)
		if !v.ime.ic.conn.Connected() {
			v.imeLog("", "IBus went: keys go to the device's keyboard")
			v.ime.ic.close()
			v.ime.ic, v.ime.icFocus = nil, false
		}
		return false
	}
	if imeTrace { // each key: when one typed, with BACON_TRACE_IME only
		v.imeLog("", "a key: keysym %#x, IBus took it %v", sym, took)
	}
	if took {
		v.ime.took[code] = true
	}
	return took
}

// imeRepeat is a key that repeats: IBus gets it again if it took it (the
// device repeats its keyboard's keys itself).
func (v *view) imeRepeat(code uint8, state uint32) {
	if v.ime.took[code] && v.ime.ic != nil && v.ime.icFocus {
		v.ime.ic.key(v.ime.keymap.keysym(code, state), uint32(code)-8, state, false)
	}
}

// ibusSignal is a signal of the input context.
func (v *view) ibusSignal(s *dbus.Signal) {
	name, ok := strings.CutPrefix(s.Name, ibusIC+".")
	if v.ime.ic == nil || !ok {
		return
	}
	switch name {
	case "CommitText":
		if len(s.Body) >= 1 {
			v.commit(ibusText(s.Body[0]))
		}
	case "UpdatePreeditText", "UpdatePreeditTextWithMode":
		if len(s.Body) >= 3 {
			text := ibusText(s.Body[0])
			if visible, _ := s.Body[2].(bool); !visible {
				text = ""
			}
			v.setMarked(text)
		}
	case "HidePreeditText":
		v.setMarked("")
	case "ForwardKeyEvent": // a key that the engine gives back
		if len(s.Body) >= 3 {
			sym, _ := s.Body[0].(uint32)
			code, _ := s.Body[1].(uint32)
			state, _ := s.Body[2].(uint32)
			if code == 0 {
				if c := v.ime.keymap.code(sym); c != 0 {
					code = uint32(c) - 8
				}
			}
			if code != 0 {
				kind := uint8(KeyDown)
				if state&ibusRelease != 0 {
					kind = KeyUp
				}
				v.c.Input(Event{Kind: kind, Code: uint16(code)})
			}
		}
	case "DeleteSurroundingText":
		if len(s.Body) >= 2 {
			off, _ := s.Body[0].(int32)
			n, _ := s.Body[1].(uint32)
			before := max(-off, 0)
			after := max(int32(n)-before, 0)
			m := []byte{IMEDelete, 0, 0, 0, 0, 0, 0, 0, 0}
			binary.LittleEndian.PutUint32(m[1:], uint32(before))
			binary.LittleEndian.PutUint32(m[5:], uint32(after))
			v.c.SendIME(m)
		}
	}
}

func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

func (v *view) setMarked(s string) {
	if s == v.ime.marked {
		return
	}
	v.imeLog(s, "compose: %d characters", utf16Len(s))
	v.ime.marked = s
	v.c.SendIME(append([]byte{IMECompose}, s...))
}

func (v *view) commit(s string) {
	v.imeLog(s, "commit: %d characters", utf16Len(s))
	v.ime.marked = ""
	if s != "" {
		v.c.SendIME(append([]byte{IMECommit}, s...))
	}
}

// imeMessage is a message of the device's input method.
func (v *view) imeMessage(m IMEMessage) {
	le := binary.LittleEndian
	switch m.Type {
	case IMEFocus:
		focus := len(m.Data) >= 4 && le.Uint32(m.Data) != 0
		if v.ime.marked != "" { // another editor, or none: what was composed is gone
			v.ime.marked = ""
			if v.ime.ic != nil {
				v.ime.ic.call("Reset")
			}
		}
		v.ime.focus = focus
		v.imeLog("", "the device's editor: %v", focus)
		v.icFocus()
		v.ime.clip.ask(v.ime.time)
	case IMECursor:
		if len(m.Data) >= 16 {
			for i := range v.ime.cursor {
				v.ime.cursor[i] = math.Float32frombits(le.Uint32(m.Data[4*i:]))
			}
			v.imeCursor()
		}
	case IMEClip:
		t := string(m.Data)
		v.imeLog(t, "the device's clipboard: %d bytes", len(t))
		v.ime.clipText = t
		v.ime.clip.set(t, v.ime.time)
	}
}

// hostClip is X's clipboard's text: it goes to the device if it changed.
func (v *view) hostClip(t string) {
	if t == v.ime.clipText {
		return
	}
	v.ime.clipText = t
	v.imeLog(t, "the computer's clipboard to the device: %d bytes", len(t))
	v.c.SendIME(append([]byte{IMEClipSet}, t...))
}

// imeCursor tells IBus where the device's cursor is on the display: where
// it shows its candidates.
func (v *view) imeCursor() {
	if v.ime.ic == nil || !v.ime.icFocus {
		return
	}
	s := v.lay.screen
	sw, sh := float64(v.mode.Width), float64(v.mode.Height)
	if v.rot&1 != 0 {
		sw, sh = sh, sw // the device's screen as turned: the window's
	}
	c := v.ime.cursor
	x, y := s.Min.X+s.Dx()/2, s.Max.Y-px(20, v.scale) // not told: the bottom of the screen
	h := px(20, v.scale)
	if c != [4]float32{} {
		x = s.Min.X + int(float64(c[0])/sw*float64(s.Dx()))
		y = s.Min.Y + int(float64(c[1])/sh*float64(s.Dy()))
		h = max(int(float64(c[3]-c[1])/sh*float64(s.Dy())), 1)
	}
	rx, ry, ok := v.x.rootPoint(v.win, x, y)
	if !ok {
		return
	}
	v.ime.ic.call("SetCursorLocation", int32(rx), int32(ry), int32(1), int32(h))
}
