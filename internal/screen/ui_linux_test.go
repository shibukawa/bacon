//go:build linux && (amd64 || arm64)

package screen

import (
	"image"
	"testing"
)

// TestLayout puts the screen at its aspect left of the toolbar, turned
// when the device is, and the buttons in the toolbar.
func TestLayout(t *testing.T) {
	m := Mode{Width: 1080, Height: 2400}
	w, h := windowSize(450, 1000, 1)
	l := makeLayout(w, h, 1, m, Rotation0)
	if l.screen != image.Rect(0, 0, 450, 1000) || l.tools.Min.X != 450 || l.tools.Dx() != toolWidth {
		t.Fatalf("upright: screen %v, tools %v", l.screen, l.tools)
	}
	if len(l.buttons) != len(toolbarItems) || !l.buttons[len(l.buttons)-1].In(l.tools) {
		t.Fatalf("buttons %v in %v", l.buttons, l.tools)
	}
	if l.button(l.buttons[2].Min.Add(image.Pt(1, 1))) != 2 || l.button(image.Pt(10, 10)) != -1 {
		t.Error("buttons not found where they are")
	}
	l = makeLayout(w, h, 1, m, Rotation90) // the same window: the screen turned fits in it
	if l.screen.Dx() != 450 || l.screen.Dy() != 203 || l.screen.Min.Y+l.screen.Max.Y-1000 > 1 {
		t.Fatalf("turned: screen %v", l.screen)
	}
	if _, h := windowSize(100, 50, 2); h != toolbarHeight(2) {
		t.Errorf("a window lower than its toolbar: %d", h)
	}
}

// TestPaint draws the toolbar, a tooltip and the dialog: opaque where the
// toolbar is, clear over the screen but for the dialog.
func TestPaint(t *testing.T) {
	l := makeLayout(500, 900, 1.5, DefaultMode, Rotation0)
	u := uiState{hover: 0, pressed: -1, tip: true, dialogHover: -1, dialogPressed: -1}
	img := paint(&l, &u)
	alpha := func(x, y int) uint8 { return img.RGBAAt(x, y).A }
	if alpha(l.tools.Min.X+1, l.h-1) != 255 || alpha(l.screen.Min.X+5, l.h-5) != 0 {
		t.Fatal("toolbar not opaque or screen not clear")
	}
	if b := l.buttons[0]; alpha(b.Min.X-px(8, 1.5)-2, b.Min.Y+b.Dy()/2) == 0 {
		t.Error("no tooltip left of the button")
	}
	u.dialog, u.dlg = true, shutdownDialog
	img = paint(&l, &u)
	box, _, buttons := dialogRects(&l, &u.dlg)
	if alpha(box.Min.X+box.Dx()/2, box.Min.Y+box.Dy()/2) != 255 || alpha(5, 5) == 0 {
		t.Error("dialog not drawn, or the screen not dimmed")
	}
	if !buttons[0].In(box) || !buttons[1].In(box) || buttons[0].Max.X > buttons[1].Min.X {
		t.Errorf("dialog's buttons %v in %v", buttons, box)
	}
}

func TestStrokeOutline(t *testing.T) {
	// A line to the right, 2 wide: from y -1 to 1, its ends round.
	out := strokeOutline(2, [][2]float64{{0, 0}, {10, 0}})
	minX, maxX, minY, maxY := 1e9, -1e9, 1e9, -1e9
	for _, p := range out {
		minX, maxX, minY, maxY = min(minX, p[0]), max(maxX, p[0]), min(minY, p[1]), max(maxY, p[1])
	}
	if minX > -0.99 || maxX < 10.99 || minY > -0.99 || maxY < 0.99 || maxX > 11.01 || minX < -1.01 {
		t.Fatalf("outline spans x %v..%v, y %v..%v", minX, maxX, minY, maxY)
	}
}

func TestParseDPIScale(t *testing.T) {
	for res, want := range map[string]float64{
		"":                                   1,
		"Xft.antialias:\t1\nXft.dpi:\t192\n": 2,
		"Xft.dpi: 144":                       1.5,
		"Xft.dpi: 120":                       1.25,
		"Xft.dpi: 72":                        1,
		"Xft.dpi: nonsense":                  1,
	} {
		if got := parseDPIScale(res); got != want {
			t.Errorf("%q: %v, want %v", res, got, want)
		}
	}
}

// TestScrollClasses reads a reply of XIQueryDevice with a device that has
// a valuator and two scroll classes.
func TestScrollClasses(t *testing.T) {
	b := make([]byte, 32)
	le.PutUint16(b[8:], 1) // one device
	dev := make([]byte, 12)
	le.PutUint16(dev[0:], 9) // id
	le.PutUint16(dev[6:], 3) // classes
	le.PutUint16(dev[8:], 5) // name length
	dev = append(dev, "mouse\x00\x00\x00"...)
	valuator := make([]byte, 44)
	le.PutUint16(valuator[0:], 2) // XIValuatorClass
	le.PutUint16(valuator[2:], 11)
	scroll := func(num, typ uint16, integral int32, frac uint32) []byte {
		c := make([]byte, 24)
		le.PutUint16(c[0:], xiScrollClass)
		le.PutUint16(c[2:], 6)
		le.PutUint16(c[6:], num)
		le.PutUint16(c[8:], typ)
		le.PutUint32(c[16:], uint32(integral))
		le.PutUint32(c[20:], frac)
		return c
	}
	b = append(b, dev...)
	b = append(b, valuator...)
	b = append(b, scroll(2, 2, 15, 0)...)
	b = append(b, scroll(3, xiScrollVertical, 0, 1<<31)...)
	got := parseScrollClasses(b)
	if len(got[9]) != 2 || got[9][2] != (scrollClass{vertical: false, increment: 15}) || got[9][3] != (scrollClass{vertical: true, increment: 0.5}) {
		t.Fatalf("classes %+v", got)
	}
}

// TestValuators reads the valuators of a motion and scrolls by their
// change, in notches.
func TestValuators(t *testing.T) {
	ev := func(vals map[int]float64) []byte {
		b := make([]byte, 84)
		le.PutUint16(b[8:], xiMotion)
		le.PutUint16(b[52:], 1)   // buttons_len
		le.PutUint16(b[54:], 1)   // valuators_len
		le.PutUint16(b[56:], 9)   // sourceid
		b = append(b, 0, 0, 0, 0) // buttons
		mask := make([]byte, 4)
		var data []byte
		for i := range 32 {
			if v, ok := vals[i]; ok {
				mask[i/8] |= 1 << (i % 8)
				ip := int32(v)
				if float64(ip) > v {
					ip--
				}
				data = le.AppendUint32(data, uint32(ip))
				data = le.AppendUint32(data, uint32((v-float64(ip))*(1<<32)))
			}
		}
		return append(append(b, mask...), data...)
	}
	if got := valuators(ev(map[int]float64{0: 100.5, 3: -2.25})); len(got) != 2 || got[0] != 100.5 || got[3] != -2.25 {
		t.Fatalf("valuators %v", got)
	}
	v := &view{lastVal: map[[2]uint16]float64{}, scrolls: map[uint16]map[uint16]scrollClass{9: {3: {vertical: true, increment: 15}, 2: {increment: 15}}}}
	if _, _, _, ok := v.scrollValuators(ev(map[int]float64{0: 10, 3: 30})); ok {
		t.Error("a first value scrolled")
	}
	dx, dy, discrete, ok := v.scrollValuators(ev(map[int]float64{0: 12, 3: 60}))
	if !ok || dx != 0 || dy != 2 || !discrete {
		t.Errorf("wheel: %v, %v, discrete %v, %v", dx, dy, discrete, ok)
	}
	dx, dy, discrete, ok = v.scrollValuators(ev(map[int]float64{2: 0, 3: 64.5}))
	if !ok || dy != 0.3 || discrete || dx != 0 {
		t.Errorf("touchpad: %v, %v, discrete %v, %v", dx, dy, discrete, ok)
	}
}
