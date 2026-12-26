package screen

// The input method's messages (kernel's ime.go, bacon-contrib's BaconIme):
// a type byte and its payload, passed as they are between the viewers and the
// input method in the device. Types 1 to 99 go to the device: text (composed,
// committed, deleted) and the computer's clipboard; 100 and up come from it.

// Types of the input method's messages.
const (
	IMECompose = 1   // UTF-8: text being composed
	IMECommit  = 2   // UTF-8: text
	IMEDelete  = 3   // i32 before, i32 after: characters around the cursor
	IMEFinish  = 4   // the composition as it is
	IMEClipSet = 5   // UTF-8: the computer's clipboard
	IMEFocus   = 101 // i32: the editor's inputType, 0 when there is none
	IMEClip    = 102 // UTF-8: the device's clipboard
	IMECursor  = 103 // f32 left, top, right, bottom: the cursor, in pixels of the screen
)

// IMEMessage is a message of the input method (Client.Next).
type IMEMessage struct {
	Type byte
	Data []byte
}

// IME gives a message of the input method to every viewer. The last focus and
// cursor go to viewers that come later too.
func (s *Server) IME(m []byte) {
	if len(m) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch m[0] {
	case IMEFocus:
		s.imeFocus = append([]byte(nil), m...)
	case IMECursor:
		s.imeCursor = append([]byte(nil), m...)
	}
	for _, v := range s.viewers {
		v.sendLocked(msgIME, m, nil)
	}
}

// imeStateLocked sends a new viewer where the editor is.
func (s *Server) imeStateLocked(v *viewer) {
	for _, m := range [][]byte{s.imeFocus, s.imeCursor} {
		if m != nil {
			v.sendLocked(msgIME, m, nil)
		}
	}
}

func getIME(d []byte) (IMEMessage, bool) {
	if len(d) == 0 {
		return IMEMessage{}, false
	}
	return IMEMessage{Type: d[0], Data: append([]byte(nil), d[1:]...)}, true
}
