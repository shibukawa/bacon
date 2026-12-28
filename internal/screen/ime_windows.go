package screen

// The Windows viewer's side of the device's input method (ime.go). While the
// device has an editor, the screen's window has an input context, so that
// Windows's input methods (Japanese and other languages, the emoji panel,
// voice typing) give it their text, which goes to the input method in the
// device: composed text as it is composed (WM_IME_COMPOSITION), then what is
// committed; Windows shows its candidates by the device's cursor, and the
// composition in the device's editor. Keys that make characters (WM_CHAR)
// go as text too, as macOS's viewer sends them. Keys that are no text
// (Return, Backspace, the arrows, Ctrl and a letter) go to the device's
// keyboard as they are, and so do all keys while there is no editor
// (games): the window has no input context then. The clipboards follow each
// other: the computer's goes to the device when the viewer is activated, the
// device's editor changes, or a key is pressed in it, if it changed; the
// device's comes to the computer when it changes.

import (
	"encoding/binary"
	"math"
	"strings"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	pImmGetContext           = imm32.NewProc("ImmGetContext")
	pImmReleaseContext       = imm32.NewProc("ImmReleaseContext")
	pImmGetCompositionString = imm32.NewProc("ImmGetCompositionStringW")
	pImmSetCompositionWindow = imm32.NewProc("ImmSetCompositionWindow")
	pImmSetCandidateWindow   = imm32.NewProc("ImmSetCandidateWindow")
	pImmNotifyIME            = imm32.NewProc("ImmNotifyIME")
	pImmAssociateCtxEx       = imm32.NewProc("ImmAssociateContextEx")

	pPeekMessage                = user32.NewProc("PeekMessageW")
	pOpenClipboard              = user32.NewProc("OpenClipboard")
	pCloseClipboard             = user32.NewProc("CloseClipboard")
	pEmptyClipboard             = user32.NewProc("EmptyClipboard")
	pGetClipboardData           = user32.NewProc("GetClipboardData")
	pSetClipboardData           = user32.NewProc("SetClipboardData")
	pGetClipboardSequenceNumber = user32.NewProc("GetClipboardSequenceNumber")
	pIsClipboardFormatAvailable = user32.NewProc("IsClipboardFormatAvailable")
	pGlobalAlloc                = kernel32.NewProc("GlobalAlloc")
	pGlobalFree                 = kernel32.NewProc("GlobalFree")
	pGlobalLock                 = kernel32.NewProc("GlobalLock")
	pGlobalUnlock               = kernel32.NewProc("GlobalUnlock")
	pGlobalSize                 = kernel32.NewProc("GlobalSize")
)

const (
	wmActivate            = 0x0006
	wmChar                = 0x0102
	wmDeadChar            = 0x0103
	wmIMEStartComposition = 0x010d
	wmIMEEndComposition   = 0x010e
	wmIMEComposition      = 0x010f
	wmIMESetContext       = 0x0281

	gcsCompStr           = 0x0008
	gcsResultStr         = 0x0800
	iscShowUIComposition = 0x80000000 // ISC_SHOWUICOMPOSITIONWINDOW
	cfUnicodeText        = 13
)

// imeVKs are the keys of the input methods themselves (on, off, convert,
// the modes of Japanese and Korean ones...), and VK_PROCESSKEY, a key that
// the input method took: none go to the device while it has an editor.
var imeVKs = map[uintptr]bool{
	0x15: true, 0x16: true, 0x17: true, 0x18: true, 0x19: true, 0x1a: true, // kana/hangul, IME on, junja, final, kanji/hanja, IME off
	0x1c: true, 0x1d: true, 0x1e: true, 0x1f: true, // convert, nonconvert, accept, mode change
	0xe5: true,                                                             // VK_PROCESSKEY
	0xf0: true, 0xf1: true, 0xf2: true, 0xf3: true, 0xf4: true, 0xf5: true, // eisu, finish, copy (katakana), auto/enlw (hankaku/zenkaku), backtab (romaji)
}

// winIME is what the viewer knows of the device's editor.
type winIME struct {
	focus   bool       // the device has an editor
	cursor  [4]float32 // where its cursor is, in pixels of the screen (as turned)
	marked  string     // what Windows's input method composes
	high    uint16     // a WM_CHAR's high surrogate, before its low one
	clipSeq uintptr    // the clipboard's sequence number, last seen
	noClip  bool       // said that the clipboard could not be opened

	// compString is the input context's composition (GCS_COMPSTR) or
	// result (GCS_RESULTSTR); tests set it, there being no input method
	// to compose.
	compString func(hwnd uintptr, kind uint32) (string, bool)
}

type compositionForm struct {
	style uint32
	pt    winPoint
	area  winRect
}

type candidateForm struct {
	index, style uint32
	pt           winPoint
	area         winRect
}

// imeLog writes what happens to the viewer's log (imeLogTo).
func (v *winView) imeLog(text, f string, a ...any) { imeLogTo(v.o.Log, text, f, a...) }

func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

// imeKey reports that a key pressed while the device has an editor is no
// key for the device's keyboard: the input method took it, or it makes text
// (its WM_CHAR, which TranslateMessage posted, says so: posted messages come
// before the keys after it, so it is the first; it has the key's scan code).
func (v *winView) imeKey(vk, lp uintptr) bool {
	if !v.ime.focus {
		return false
	}
	v.syncClipboard()
	if imeVKs[vk] {
		return true
	}
	var m winMsg
	text := false
	if r, _, _ := pPeekMessage.Call(uintptr(unsafe.Pointer(&m)), v.scr, wmChar, wmDeadChar, 0 /* PM_NOREMOVE */); r != 0 {
		ours := (m.lParam>>16)&0x1ff == (lp>>16)&0x1ff
		text = ours && (m.message == wmDeadChar || isText(uint16(m.wParam)))
	}
	if imeTrace { // each key: when one typed, with BACON_TRACE_IME only
		v.imeLog("", "a key: VK %#x, text %v", vk, text)
	}
	return text
}

// isText reports that a character of WM_CHAR is text, not a control
// character (Return, Backspace, Tab, Escape, Ctrl and a letter), whose key
// goes to the device as it is.
func isText(c uint16) bool { return c >= 0x20 && c != 0x7f }

// imeChar is a character of a key (WM_CHAR), or of what sends characters
// (VK_PACKET: the emoji panel, the touch keyboard): text, while the device
// has an editor.
func (v *winView) imeChar(c uint16) {
	if !v.ime.focus {
		return
	}
	switch {
	case utf16.IsSurrogate(rune(c)) && c < 0xdc00:
		v.ime.high = c
	case utf16.IsSurrogate(rune(c)):
		if h := v.ime.high; h != 0 {
			v.ime.high = 0
			v.commit(string(utf16.DecodeRune(rune(h), rune(c))))
		}
	case isText(c):
		v.ime.high = 0
		v.commit(string(rune(c)))
	}
}

// imeComposition is a change of the input method's composition: what it
// committed, then what it composes now.
func (v *winView) imeComposition(lp uintptr) {
	get := v.ime.compString
	if get == nil {
		get = immString
	}
	if lp&gcsResultStr != 0 {
		if s, ok := get(v.scr, gcsResultStr); ok {
			v.commit(s)
		}
	}
	switch {
	case lp&gcsCompStr != 0:
		if s, ok := get(v.scr, gcsCompStr); ok {
			v.setMarked(s)
		}
	case lp&gcsResultStr == 0:
		v.setMarked("") // all of it deleted
	}
	v.placeIME()
}

// endComposition: the input method composes no more. What it did not
// commit was cancelled.
func (v *winView) endComposition() {
	v.setMarked("")
}

func (v *winView) setMarked(s string) {
	if s == v.ime.marked {
		return
	}
	v.imeLog(s, "compose: %d characters", utf16Len(s))
	v.ime.marked = s
	v.c.SendIME(append([]byte{IMECompose}, s...))
}

func (v *winView) commit(s string) {
	v.imeLog(s, "commit: %d characters", utf16Len(s))
	v.ime.marked = ""
	if s != "" {
		v.c.SendIME(append([]byte{IMECommit}, s...))
	}
}

// immString is the window's input context's composition or result.
func immString(hwnd uintptr, kind uint32) (string, bool) {
	h, _, _ := pImmGetContext.Call(hwnd)
	if h == 0 {
		return "", false
	}
	defer pImmReleaseContext.Call(hwnd, h)
	r, _, _ := pImmGetCompositionString.Call(h, uintptr(kind), 0, 0)
	n := int32(r) // bytes
	if n <= 0 {
		return "", n == 0
	}
	buf := make([]uint16, n/2)
	r, _, _ = pImmGetCompositionString.Call(h, uintptr(kind), uintptr(unsafe.Pointer(&buf[0])), uintptr(n))
	if int32(r) < 0 {
		return "", false
	}
	return string(utf16.Decode(buf[:min(int(int32(r))/2, len(buf))])), true
}

// imeMessage is a message of the device's input method.
func (v *winView) imeMessage(m IMEMessage) {
	le := binary.LittleEndian
	switch m.Type {
	case IMEFocus:
		focus := len(m.Data) >= 4 && le.Uint32(m.Data) != 0
		if focus != v.ime.focus {
			v.ime.focus = focus
			v.inputContext(focus)
		}
		v.imeLog("", "the device's editor: %v", focus)
		v.syncClipboard()
	case IMECursor:
		if len(m.Data) >= 16 {
			for i := range v.ime.cursor {
				v.ime.cursor[i] = math.Float32frombits(le.Uint32(m.Data[4*i:]))
			}
			v.placeIME()
		}
	case IMEClip:
		v.imeLog(string(m.Data), "the device's clipboard: %d bytes", len(m.Data))
		v.setClipboard(string(m.Data))
	}
}

// inputContext gives the screen's window the thread's input context (on),
// so that the input methods are its, or takes it (keys are keys then); what
// was being composed is dropped.
func (v *winView) inputContext(on bool) {
	if on {
		pImmAssociateCtxEx.Call(v.scr, 0, 0x10 /* IACE_DEFAULT */)
		v.placeIME()
		return
	}
	v.ime.marked, v.ime.high = "", 0
	if h, _, _ := pImmGetContext.Call(v.scr); h != 0 {
		pImmNotifyIME.Call(h, 0x15 /* NI_COMPOSITIONSTR */, 0x4 /* CPS_CANCEL */, 0)
		pImmReleaseContext.Call(v.scr, h)
	}
	pImmAssociateCtx.Call(v.scr, 0)
}

// placeIME tells the input method where the device's cursor is: where
// Windows shows its candidates, below it.
func (v *winView) placeIME() {
	if !v.ime.focus {
		return
	}
	h, _, _ := pImmGetContext.Call(v.scr)
	if h == 0 {
		return
	}
	defer pImmReleaseContext.Call(v.scr, h)
	r := v.cursorRect()
	cf := compositionForm{style: 0x20 /* CFS_FORCE_POSITION */, pt: winPoint{r.Left, r.Top}, area: r}
	pImmSetCompositionWindow.Call(h, uintptr(unsafe.Pointer(&cf)))
	cand := candidateForm{style: 0x80 /* CFS_EXCLUDE */, pt: winPoint{r.Left, r.Bottom}, area: r}
	pImmSetCandidateWindow.Call(h, uintptr(unsafe.Pointer(&cand)))
}

// cursorRect is where the device's cursor is in the screen's window.
func (v *winView) cursorRect() winRect {
	var c winRect
	pGetClientRect.Call(v.scr, uintptr(unsafe.Pointer(&c)))
	sw, sh := float64(v.mode.Width), float64(v.mode.Height)
	if v.rot&1 != 0 {
		sw, sh = sh, sw // the device's screen as turned: the window's
	}
	cur := v.ime.cursor
	if cur == [4]float32{} || sw <= 0 || sh <= 0 { // not told: the bottom of the window
		return winRect{c.w() / 2, c.h() - v.scale(20), c.w()/2 + 1, c.h()}
	}
	x := func(f float32) int32 { return int32(float64(f) / sw * float64(c.w())) }
	y := func(f float32) int32 { return int32(float64(f) / sh * float64(c.h())) }
	r := winRect{x(cur[0]), y(cur[1]), x(cur[0]) + 1, y(cur[3])}
	r.Bottom = max(r.Bottom, r.Top+1)
	return r
}

// openClipboard opens the clipboard, which another program may have open
// for a moment.
func (v *winView) openClipboard() bool {
	var err error
	for i := 0; i < 10; i++ {
		var r uintptr
		if r, _, err = pOpenClipboard.Call(v.main); r != 0 {
			v.ime.noClip = false
			return true
		}
		if err == windows.ERROR_ACCESS_DENIED {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !v.ime.noClip {
		v.ime.noClip = true
		why := "another program has it open"
		if err == windows.ERROR_ACCESS_DENIED {
			why = "denied to the viewer (a restricted token, a sandbox?)"
		}
		v.imeLog("", "the clipboard cannot be opened: %s", why)
	}
	return false
}

// syncClipboard gives the device the computer's clipboard, if it changed.
func (v *winView) syncClipboard() {
	n, _, _ := pGetClipboardSequenceNumber.Call()
	if n == v.ime.clipSeq {
		return
	}
	if r, _, _ := pIsClipboardFormatAvailable.Call(cfUnicodeText); r == 0 {
		v.ime.clipSeq = n // no text: nothing for the device
		return
	}
	if !v.openClipboard() {
		return // next time
	}
	t, ok := clipboardText()
	pCloseClipboard.Call()
	v.ime.clipSeq = n
	if !ok {
		return
	}
	t = strings.ReplaceAll(t, "\r\n", "\n")
	v.imeLog(t, "the computer's clipboard to the device: %d bytes", len(t))
	v.c.SendIME(append([]byte{IMEClipSet}, t...))
}

// clipboardText is the open clipboard's text.
func clipboardText() (string, bool) {
	h, _, _ := pGetClipboardData.Call(cfUnicodeText)
	if h == 0 {
		return "", false
	}
	p, _, _ := pGlobalLock.Call(h)
	if p == 0 {
		return "", false
	}
	defer pGlobalUnlock.Call(h)
	size, _, _ := pGlobalSize.Call(h)
	u := unsafe.Slice((*uint16)(unsafe.Pointer(&memAt(p, uint64(size))[0])), size/2)
	for i, c := range u {
		if c == 0 {
			u = u[:i]
			break
		}
	}
	return string(utf16.Decode(u)), true
}

// setClipboard puts the device's clipboard's text on the computer's, with
// Windows's line ends.
func (v *winView) setClipboard(s string) {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
	u, err := windows.UTF16FromString(strings.ReplaceAll(s, "\x00", ""))
	if err != nil || !v.openClipboard() {
		return
	}
	defer func() {
		pCloseClipboard.Call()
		v.ime.clipSeq, _, _ = pGetClipboardSequenceNumber.Call()
	}()
	pEmptyClipboard.Call()
	h, _, _ := pGlobalAlloc.Call(0x2 /* GMEM_MOVEABLE */, uintptr(2*len(u)))
	if h == 0 {
		return
	}
	p, _, _ := pGlobalLock.Call(h)
	if p == 0 {
		pGlobalFree.Call(h)
		return
	}
	copy(unsafe.Slice((*uint16)(unsafe.Pointer(&memAt(p, uint64(2*len(u)))[0])), len(u)), u)
	pGlobalUnlock.Call(h)
	if r, _, _ := pSetClipboardData.Call(cfUnicodeText, h); r == 0 {
		pGlobalFree.Call(h) // the clipboard did not take it
	}
}
