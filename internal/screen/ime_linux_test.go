//go:build linux && (amd64 || arm64)

package screen

import (
	"slices"
	"testing"

	"github.com/godbus/dbus/v5"
)

func TestKeysym(t *testing.T) {
	// Key codes 38 (a), 10 (1), 87 (KP_1), 49 (a key of two groups).
	m := &keymap{min: 8, per: 4, syms: make([]uint32, 4*100)}
	set := func(code uint8, s ...uint32) { copy(m.syms[4*int(code-8):], s) }
	set(38, 'a', 'A')
	set(10, '1', '!')
	set(87, 0xff9c /* KP_End */, 0xffb1 /* KP_1 */)
	set(49, 'q', 'Q', 0x6c0 /* Cyrillic */, 0x6e0)
	set(50, 0xe9) // é, its upper case not given
	for _, c := range []struct {
		code  uint8
		state uint32
		want  uint32
	}{
		{38, 0, 'a'}, {38, xShift, 'A'}, {38, xLock, 'A'}, {38, xLock | xShift, 'a'},
		{10, 0, '1'}, {10, xShift, '!'}, {10, xLock, '1'},
		{87, 0, 0xff9c}, {87, xNumLock, 0xffb1}, {87, xNumLock | xShift, 0xff9c},
		{49, 0, 'q'}, {49, 1 << 13, 0x6c0}, {49, 1<<13 | xShift, 0x6e0},
		{50, 0, 0xe9}, {50, xShift, 0xc9},
		{7, 0, 0}, {200, 0, 0},
	} {
		if got := m.keysym(c.code, c.state); got != c.want {
			t.Errorf("keysym(%d, %#x) = %#x, want %#x", c.code, c.state, got, c.want)
		}
	}
	if c := m.code(0xffb1); c != 87 {
		t.Errorf("code of KP_1: %d", c)
	}
}

func TestIBusText(t *testing.T) {
	v := dbus.MakeVariant([]any{"IBusText", map[string]dbus.Variant{}, "日本語", dbus.MakeVariant([]any{"IBusAttrList"})})
	if s := ibusText(v); s != "日本語" {
		t.Errorf("ibusText: %q", s)
	}
	if s := ibusText(dbus.MakeVariant("x")); s != "" {
		t.Errorf("ibusText of no IBusText: %q", s)
	}
	if d := ibusDisplays("wayland-0", ":1.0"); !slices.Equal(d, []string{"unix-wayland-0", "unix-1"}) {
		t.Errorf("ibusDisplays: %q", d)
	}
	if d := ibusDisplays("/run/user/1000/wayland-1", "host:2"); !slices.Equal(d, []string{"unix-wayland-1", "host-2"}) {
		t.Errorf("ibusDisplays: %q", d)
	}
}
