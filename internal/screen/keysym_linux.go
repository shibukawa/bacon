//go:build linux && (amd64 || arm64)

package screen

// The keysyms of keys, which IBus wants (ime_linux.go): the core
// protocol's keyboard mapping, read as Xlib's XLookupKeysym does with the
// state of a key event.

// Modifier bits of X's state beyond those of xcb_linux.go.
const (
	xLock    = 1 << 1
	xNumLock = 1 << 4 // Mod2, where X puts Num Lock
)

// keymap is the keyboard's mapping (xcb.keymap).
type keymap struct {
	min  uint8
	per  int
	syms []uint32
}

// keysym is the keysym of X key code code with state.
func (m *keymap) keysym(code uint8, state uint32) uint32 {
	if m == nil || m.per <= 0 || code < m.min {
		return 0
	}
	i := int(code-m.min) * m.per
	if i+m.per > len(m.syms) {
		return 0
	}
	ks := m.syms[i : i+m.per]
	group := 0
	if (state>>13)&3 != 0 && m.per >= 4 && (ks[2] != 0 || ks[3] != 0) {
		group = 2 // XKB's second group, as the core protocol has it
	}
	lower, upper := ks[group], uint32(0)
	if m.per > group+1 {
		upper = ks[group+1]
	}
	if upper == 0 {
		lower, upper = keysymCase(lower)
	}
	shift := state&xShift != 0
	if state&xNumLock != 0 && isKeypad(upper) {
		if shift {
			return lower
		}
		return upper
	}
	if state&xLock != 0 {
		if l, u := keysymCase(lower); l != u && lower == l {
			shift = !shift // Caps Lock: letters
		}
	}
	if shift {
		return upper
	}
	return lower
}

func isKeypad(k uint32) bool { return k >= 0xff80 && k <= 0xffbd || k >= 0x11000000 && k <= 0x1100ffff }

// keysymCase is the lower and upper case of k: of Latin-1's letters and of
// keysyms of Unicode characters; k twice for others.
func keysymCase(k uint32) (lower, upper uint32) {
	switch {
	case k >= 'A' && k <= 'Z', k >= 0xc0 && k <= 0xde && k != 0xd7:
		return k + 0x20, k
	case k >= 'a' && k <= 'z', k >= 0xe0 && k <= 0xfe && k != 0xf7:
		return k, k - 0x20
	}
	return k, k
}

// code is an X key code of keysym k, 0 if no key has it.
func (m *keymap) code(k uint32) uint8 {
	if m == nil || m.per <= 0 || k == 0 {
		return 0
	}
	for i, s := range m.syms {
		if s == k {
			return m.min + uint8(i/m.per)
		}
	}
	return 0
}
