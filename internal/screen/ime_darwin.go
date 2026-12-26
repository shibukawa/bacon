//go:build darwin && arm64

package screen

// The viewer's side of the device's input method (ime.go): the screen's view
// is an NSTextInputClient, so that macOS's input methods (Japanese and other
// languages, the emoji picker, dictation) give it their text, which goes to
// the input method in the device: composed text as it is composed, then what
// is committed. Keys go to them only while the device has an editor; keys
// that are no text (Return, Delete, the arrows: doCommandBySelector) and keys
// while there is no editor (games) go to the device's keyboard as they are.
// The clipboards follow each other: the Mac's goes to the device when the
// viewer comes to the front or the device's editor changes, the device's
// comes to the Mac when it changes.

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"structs"
	"time"
	"unsafe"

	"github.com/ebitengine/purego/objc"
)

type nsRange struct {
	_        structs.HostLayout
	Loc, Len uint64
}

const nsNotFound = math.MaxInt64

var (
	selString          = objc.RegisterName("string")
	selUTF8String      = objc.RegisterName("UTF8String")
	selInputContext    = objc.RegisterName("inputContext")
	selHandleEvent     = objc.RegisterName("handleEvent:")
	selDiscardMarked   = objc.RegisterName("discardMarkedText")
	selGeneral         = objc.RegisterName("generalPasteboard")
	selChangeCount     = objc.RegisterName("changeCount")
	selStringForType   = objc.RegisterName("stringForType:")
	selClearContents   = objc.RegisterName("clearContents")
	selSetStringForTyp = objc.RegisterName("setString:forType:")
)

// imeTrace (BACON_TRACE_IME) adds what is typed and copied to the log of
// the input methods (Options.Log), and prints it.
var imeTrace = os.Getenv("BACON_TRACE_IME") != ""

// imeLog writes what happens to the viewer's log (Options.Log). text is
// what was typed or copied: only with BACON_TRACE_IME, which also prints the
// line.
func (v *view) imeLog(text, f string, a ...any) {
	line := time.Now().Format("2006-01-02 15:04:05.000 ") + "ime: " + fmt.Sprintf(f, a...)
	if imeTrace && text != "" {
		line += fmt.Sprintf(" %q", text)
	}
	if v.o.Log != nil {
		fmt.Fprintln(v.o.Log, line)
	}
	if imeTrace {
		fmt.Fprintln(os.Stderr, "bacon: "+line)
	}
}

// imeState is what the viewer knows of the device's editor.
type imeState struct {
	focus        bool       // the device has an editor
	cursor       [4]float32 // where its cursor is, in pixels of the screen (as turned)
	marked       string     // what macOS's input method composes
	raw          bool       // the key being handled is no text: it goes as it is
	down         map[uint16]bool
	pbCount      int64 // the Mac's clipboard's change count, last seen
	noPasteboard bool  // said once
}

// imeMethods are NSTextInputClient's methods, for the view's class.
func imeMethods() []objc.MethodDef {
	return []objc.MethodDef{
		{Cmd: objc.RegisterName("hasMarkedText"), Fn: func(objc.ID, objc.SEL) bool { return theView.ime.marked != "" }},
		{Cmd: objc.RegisterName("markedRange"), Fn: func(objc.ID, objc.SEL) nsRange {
			if n := utf16Len(theView.ime.marked); n > 0 {
				return nsRange{Loc: 0, Len: uint64(n)}
			}
			return nsRange{Loc: nsNotFound}
		}},
		{Cmd: objc.RegisterName("selectedRange"), Fn: func(objc.ID, objc.SEL) nsRange {
			return nsRange{Loc: uint64(utf16Len(theView.ime.marked))}
		}},
		{Cmd: objc.RegisterName("setMarkedText:selectedRange:replacementRange:"), Fn: func(_ objc.ID, _ objc.SEL, s objc.ID, _, _ nsRange) {
			theView.setMarked(nsText(s))
		}},
		{Cmd: objc.RegisterName("unmarkText"), Fn: func(objc.ID, objc.SEL) {
			if theView.ime.marked != "" {
				theView.ime.marked = ""
				theView.c.SendIME([]byte{IMEFinish})
			}
		}},
		{Cmd: objc.RegisterName("validAttributesForMarkedText"), Fn: func(objc.ID, objc.SEL) objc.ID {
			return objc.ID(objc.GetClass("NSArray")).Send(objc.RegisterName("array"))
		}},
		{Cmd: objc.RegisterName("attributedSubstringForProposedRange:actualRange:"), Fn: func(objc.ID, objc.SEL, nsRange, uintptr) objc.ID {
			return 0 // the device's text is the device's
		}},
		{Cmd: objc.RegisterName("insertText:replacementRange:"), Fn: func(_ objc.ID, _ objc.SEL, s objc.ID, _ nsRange) {
			theView.commit(nsText(s))
		}},
		{Cmd: objc.RegisterName("characterIndexForPoint:"), Fn: func(objc.ID, objc.SEL, nsPoint) uint64 { return nsNotFound }},
		{Cmd: objc.RegisterName("firstRectForCharacterRange:actualRange:"), Fn: func(self objc.ID, _ objc.SEL, _ nsRange, _ uintptr) nsRect {
			return theView.cursorRect(self)
		}},
		{Cmd: objc.RegisterName("doCommandBySelector:"), Fn: func(objc.ID, objc.SEL, objc.SEL) {
			theView.ime.raw = true // Return, Delete, the arrows...: the key as it is
		}},
	}
}

// nsText is an NSString's or NSAttributedString's text.
func nsText(s objc.ID) string {
	if s == 0 {
		return ""
	}
	if objc.Send[bool](s, objc.RegisterName("isKindOfClass:"), objc.ID(objc.GetClass("NSAttributedString"))) {
		s = s.Send(selString)
	}
	p := objc.Send[*byte](s, selUTF8String)
	if p == nil {
		return ""
	}
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return string(unsafe.Slice(p, n))
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func (v *view) setMarked(s string) {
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

// imeKey offers a key to macOS's input methods while the device has an
// editor. It reports whether they took it: text, or the composition. Keys
// they take not go to the device's keyboard (nor their release).
func (v *view) imeKey(e objc.ID, down bool, code uint16) bool {
	if v.ime.down == nil {
		v.ime.down = map[uint16]bool{}
	}
	if !down {
		if v.ime.down[code] {
			delete(v.ime.down, code)
			return false // the device got its press: it gets its release
		}
		return v.ime.focus
	}
	if !v.ime.focus {
		return false
	}
	v.syncClipboard()
	v.ime.raw = false
	ctx := v.nv.Send(selInputContext)
	if ctx == 0 {
		v.imeLog("", "a key: the view has no input context")
		return false
	}
	took := objc.Send[bool](ctx, selHandleEvent, e)
	if imeTrace { // each key: when one typed, with BACON_TRACE_IME only
		v.imeLog("", "a key: the input method took it %v, as it is %v", took, v.ime.raw)
	}
	if !took || v.ime.raw {
		v.ime.down[code] = true
		return false
	}
	return true
}

// imeMessage is a message of the device's input method.
func (v *view) imeMessage(m IMEMessage) {
	le := binary.LittleEndian
	switch m.Type {
	case IMEFocus:
		focus := len(m.Data) >= 4 && le.Uint32(m.Data) != 0
		if !focus && v.ime.marked != "" {
			v.ime.marked = ""
			if ctx := v.nv.Send(selInputContext); ctx != 0 {
				ctx.Send(selDiscardMarked)
			}
		}
		v.ime.focus = focus
		v.imeLog("", "the device's editor: %v", focus)
		v.syncClipboard()
	case IMECursor:
		if len(m.Data) >= 16 {
			for i := range v.ime.cursor {
				v.ime.cursor[i] = math.Float32frombits(le.Uint32(m.Data[4*i:]))
			}
		}
	case IMEClip:
		v.imeLog(string(m.Data), "the device's clipboard: %d bytes", len(m.Data))
		pb := objc.ID(objc.GetClass("NSPasteboard")).Send(selGeneral)
		pb.Send(selClearContents)
		pb.Send(selSetStringForTyp, nsString(string(m.Data)), nsString("public.utf8-plain-text"))
		v.ime.pbCount = objc.Send[int64](pb, selChangeCount)
	}
}

// syncClipboard gives the device the Mac's clipboard, if it changed.
func (v *view) syncClipboard() {
	pb := objc.ID(objc.GetClass("NSPasteboard")).Send(selGeneral)
	n := objc.Send[int64](pb, selChangeCount)
	if pb == 0 {
		if !v.ime.noPasteboard {
			v.ime.noPasteboard = true
			v.imeLog("", "no pasteboard: the viewer is not in the user's login session (started by a daemon, an agent, SSH?)")
		}
		return
	}
	if n == v.ime.pbCount {
		return
	}
	v.ime.pbCount = n
	if s := pb.Send(selStringForType, nsString("public.utf8-plain-text")); s != 0 {
		t := nsText(s)
		v.imeLog(t, "the Mac's clipboard to the device: %d bytes", len(t))
		v.c.SendIME(append([]byte{IMEClipSet}, t...))
	}
}

// cursorRect is where the device's cursor is, on the Mac's screen: where
// macOS shows the candidates of its input method.
func (v *view) cursorRect(self objc.ID) nsRect {
	b := objc.Send[nsRect](self, selBounds)
	sw, sh := float64(v.mode.Width), float64(v.mode.Height)
	if v.rot&1 != 0 {
		sw, sh = sh, sw // the device's screen as turned: the view's
	}
	c := v.ime.cursor
	r := nsRect{Origin: nsPoint{X: float64(c[0]) / sw * b.Size.W, Y: float64(c[1]) / sh * b.Size.H},
		Size: nsSize{W: 1, H: max(float64(c[3]-c[1])/sh*b.Size.H, 1)}}
	if c == [4]float32{} { // not told: the bottom of the view
		r = nsRect{Origin: nsPoint{X: b.Size.W / 2, Y: b.Size.H - 20}, Size: nsSize{W: 1, H: 20}}
	}
	// The view is flipped: its rect to the window's, then the screen's.
	r = objc.Send[nsRect](self, objc.RegisterName("convertRect:toView:"), r, objc.ID(0))
	return objc.Send[nsRect](v.win, objc.RegisterName("convertRectToScreen:"), r)
}
