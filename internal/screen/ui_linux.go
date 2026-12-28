//go:build linux && (amd64 || arm64)

package screen

import (
	"image"
	"image/color"
	"image/draw"
	"math"
	"strings"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/vector"
)

// What the viewer draws itself, in a picture of the window's size that
// goes over the screen: the toolbar on the right of the window (the SDK
// emulator's, beside the screen as on macOS), its tooltips, and the dialog
// of Shut Down. Icons are paths on a grid of 24, as symbols are.

// layout is where things are in a window of w x h pixels.
type layout struct {
	w, h    int
	scale   float64
	screen  image.Rectangle // the screen, at its aspect (turned), in the middle of what is left of the toolbar
	tools   image.Rectangle
	buttons []image.Rectangle
}

const (
	toolWidth  = 52 // pixels at scale 1
	toolButton = 40
	toolPad    = 6
)

func px(v, scale float64) int { return int(math.Round(v * scale)) }

// toolbarHeight is the height that the toolbar needs.
func toolbarHeight(scale float64) int {
	return len(toolbarItems)*(px(toolButton, scale)+px(toolPad, scale)) + px(toolPad, scale)
}

// makeLayout lays out a window of w x h for a screen of mode turned rot.
func makeLayout(w, h int, scale float64, m Mode, rot int) layout {
	l := layout{w: w, h: h, scale: scale}
	tw := px(toolWidth, scale)
	l.tools = image.Rect(w-tw, 0, w, h)
	sw, sh := float64(m.Width), float64(m.Height)
	if rot%2 == 1 {
		sw, sh = sh, sw
	}
	aw, ah := float64(max(w-tw, 1)), float64(max(h, 1))
	fw, fh := aw, aw*sh/sw
	if fh > ah {
		fw, fh = ah*sw/sh, ah
	}
	x0, y0 := int(math.Round((aw-fw)/2)), int(math.Round((ah-fh)/2))
	l.screen = image.Rect(x0, y0, x0+int(math.Round(fw)), y0+int(math.Round(fh)))
	b, pad := px(toolButton, scale), px(toolPad, scale)
	x := w - tw + (tw-b)/2
	for i := range toolbarItems {
		y := pad + i*(b+pad)
		l.buttons = append(l.buttons, image.Rect(x, y, x+b, y+b))
	}
	return l
}

// button is the toolbar's button at p, -1 for none.
func (l *layout) button(p image.Point) int {
	for i, b := range l.buttons {
		if p.In(b) {
			return i
		}
	}
	return -1
}

// windowSize is the window's size for a screen of sw x sh pixels shown.
func windowSize(sw, sh int, scale float64) (int, int) {
	return sw + px(toolWidth, scale), max(sh, toolbarHeight(scale))
}

// uiState is what the picture shows besides the toolbar.
type uiState struct {
	hover, pressed int  // toolbar buttons, -1 for none
	tip            bool // the tooltip of hover
	dialog         bool // on, with dlg
	dlg            dialogBox
	dialogHover    int // its buttons, -1 none
	dialogPressed  int
}

// dialogBox is what a dialog says, and its buttons, left to right: the last
// is Enter's, the first Escape's.
type dialogBox struct {
	title   string
	text    []string // paragraphs
	buttons []string
	red     int // the button in red, -1 for none
}

// The dialog of Shut Down.
var shutdownDialog = dialogBox{
	title:   "Shut down the device now?",
	text:    []string{"It stops at once, as when its battery is pulled: what its apps have not saved is lost."},
	buttons: []string{"Cancel", "Shut Down"},
	red:     1,
}

var (
	colToolbar = color.RGBA{0x2b, 0x2c, 0x30, 0xff}
	colHover   = color.RGBA{0x3c, 0x3d, 0x42, 0xff}
	colPressed = color.RGBA{0x55, 0x56, 0x5c, 0xff}
	colIcon    = color.RGBA{0xe8, 0xea, 0xed, 0xff}
	colRed     = color.RGBA{0xe0, 0x45, 0x3a, 0xff}
	colTip     = color.RGBA{0x3c, 0x3d, 0x42, 0xf0}
	colDialog  = color.RGBA{0x30, 0x31, 0x35, 0xff}
	colDim     = color.RGBA{0, 0, 0, 0x90}
	colText    = color.RGBA{0xe8, 0xea, 0xed, 0xff}
	colButton  = color.RGBA{0x48, 0x49, 0x4e, 0xff}
)

// paint draws the picture: transparent but for what the viewer has.
func paint(l *layout, u *uiState) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, l.w, l.h))
	draw.Draw(img, l.tools, image.NewUniform(colToolbar), image.Point{}, draw.Src)
	for i, b := range l.buttons {
		if i == u.pressed {
			roundRect(img, b, l.scale*6, colPressed)
		} else if i == u.hover && !u.dialog {
			roundRect(img, b, l.scale*6, colHover)
		}
		it := toolbarItems[i]
		c := colIcon
		if it.red {
			c = colRed
		}
		size := 24 * l.scale
		ctr := b.Min.Add(b.Size().Div(2))
		it.icon(&pen{dst: img, box: b, ox: float64(ctr.X) - size/2 - float64(b.Min.X), oy: float64(ctr.Y) - size/2 - float64(b.Min.Y), k: size / 24, col: c})
	}
	if u.tip && u.hover >= 0 && !u.dialog {
		paintTip(img, l, u.hover)
	}
	if u.dialog {
		paintDialog(img, l, u)
	}
	return img
}

// paintTip puts the tooltip of button i to its left.
func paintTip(img *image.RGBA, l *layout, i int) {
	k := textScale(l.scale)
	text := toolbarItems[i].tip
	tw, th := textWidth(text)*k, 13*k
	pad := px(6, l.scale)
	b := l.buttons[i]
	r := image.Rect(b.Min.X-px(8, l.scale)-tw-2*pad, 0, b.Min.X-px(8, l.scale), th+2*pad)
	r = r.Add(image.Pt(0, b.Min.Y+(b.Dy()-r.Dy())/2))
	if r.Min.X < 0 {
		r = r.Add(image.Pt(-r.Min.X, 0))
	}
	roundRect(img, r, l.scale*4, colTip)
	drawText(img, r.Min.X+pad, r.Min.Y+pad, text, k, colText)
}

// dialogRects are the dialog's box, its lines and its buttons.
func dialogRects(l *layout, d *dialogBox) (box image.Rectangle, lines []string, buttons []image.Rectangle) {
	k := textScale(l.scale)
	pad := px(16, l.scale)
	w := min(px(440, l.scale), l.w-2*px(8, l.scale))
	for _, t := range d.text {
		lines = append(lines, wrap(t, max((w-2*pad)/(7*k), 10))...)
	}
	bh := 13*k + 2*px(8, l.scale)
	h := pad + 13*k + px(10, l.scale) + len(lines)*15*k + px(16, l.scale) + bh + pad
	box = image.Rect(0, 0, w, h).Add(image.Pt((l.w-w)/2, (l.h-h)/2))
	bw := 0
	for _, b := range d.buttons {
		bw = max(bw, textWidth(b)*k+2*px(14, l.scale))
	}
	y := box.Max.Y - pad - bh
	buttons = make([]image.Rectangle, len(d.buttons))
	r := image.Rect(box.Max.X-pad-bw, y, box.Max.X-pad, y+bh)
	for i := len(buttons) - 1; i >= 0; i-- {
		buttons[i] = r
		r = r.Sub(image.Pt(bw+px(10, l.scale), 0))
	}
	return box, lines, buttons
}

func paintDialog(img *image.RGBA, l *layout, u *uiState) {
	draw.Draw(img, img.Bounds(), image.NewUniform(colDim), image.Point{}, draw.Over)
	k := textScale(l.scale)
	box, lines, buttons := dialogRects(l, &u.dlg)
	roundRect(img, box, l.scale*10, colDialog)
	pad := px(16, l.scale)
	drawText(img, box.Min.X+pad, box.Min.Y+pad, u.dlg.title, k, colText)
	y := box.Min.Y + pad + 13*k + px(10, l.scale)
	for _, s := range lines {
		drawText(img, box.Min.X+pad, y, s, k, color.RGBA{0xbd, 0xc1, 0xc6, 0xff})
		y += 15 * k
	}
	for i, label := range u.dlg.buttons {
		c := colButton
		if i == u.dlg.red {
			c = colRed
		}
		if u.dialogPressed == i || u.dialogHover == i {
			c = lighten(c)
		}
		b := buttons[i]
		roundRect(img, b, l.scale*6, c)
		drawText(img, b.Min.X+(b.Dx()-textWidth(label)*k)/2, b.Min.Y+(b.Dy()-13*k)/2, label, k, colText)
	}
}

func lighten(c color.RGBA) color.RGBA {
	f := func(v uint8) uint8 { return uint8(min(255, int(v)+0x18)) }
	return color.RGBA{f(c.R), f(c.G), f(c.B), c.A}
}

func wrap(s string, width int) []string {
	var lines []string
	cur := ""
	for _, w := range strings.Fields(s) {
		if cur != "" && len(cur)+1+len(w) > width {
			lines = append(lines, cur)
			cur = ""
		}
		if cur != "" {
			cur += " "
		}
		cur += w
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	return lines
}

// Text is basicfont's 7x13, scaled by whole pixels on large displays.
func textScale(scale float64) int { return max(1, int(math.Round(scale))) }

func textWidth(s string) int { return 7 * len([]rune(s)) }

// drawText draws s with its top left at x, y, k times as large.
func drawText(dst *image.RGBA, x, y int, s string, k int, c color.RGBA) {
	small := image.NewRGBA(image.Rect(0, 0, textWidth(s), 13))
	d := font.Drawer{Dst: small, Src: image.NewUniform(c), Face: basicfont.Face7x13, Dot: fixed.P(0, 11)}
	d.DrawString(s)
	r := image.Rect(x, y, x+small.Rect.Dx()*k, y+13*k)
	xdraw.NearestNeighbor.Scale(dst, r, small, small.Bounds(), draw.Over, nil)
}

// roundRect fills r with corners of radius rad.
func roundRect(dst *image.RGBA, r image.Rectangle, rad float64, c color.RGBA) {
	rad = min(rad, float64(min(r.Dx(), r.Dy()))/2)
	p := &pen{dst: dst, box: r, k: 1, col: c}
	w, h := float64(r.Dx()), float64(r.Dy())
	var pts [][2]float64
	corner := func(cx, cy, a0 float64) {
		for i := 0; i <= 6; i++ {
			a := (a0 + float64(i)*15) * math.Pi / 180
			pts = append(pts, [2]float64{cx + rad*math.Cos(a), cy + rad*math.Sin(a)})
		}
	}
	corner(w-rad, rad, -90)
	corner(w-rad, h-rad, 0)
	corner(rad, h-rad, 90)
	corner(rad, rad, 180)
	p.fill(pts...)
}

// pen draws in box of dst, at points of the icon's grid (k pixels each,
// from ox, oy in the box).
type pen struct {
	dst    *image.RGBA
	box    image.Rectangle
	ox, oy float64
	k      float64
	col    color.RGBA
}

func (p *pen) at(q [2]float64) (float32, float32) {
	return float32(p.ox + q[0]*p.k), float32(p.oy + q[1]*p.k)
}

// fill fills the polygons (each a list of points; the later ones, wound the
// other way, cut holes).
func (p *pen) fill(pts ...[2]float64) { p.fillPolys(pts) }

func (p *pen) fillPolys(polys ...[][2]float64) {
	z := vector.NewRasterizer(p.box.Dx(), p.box.Dy())
	z.DrawOp = draw.Over
	for _, poly := range polys {
		if len(poly) < 3 {
			continue
		}
		z.MoveTo(p.at(poly[0]))
		for _, q := range poly[1:] {
			z.LineTo(p.at(q))
		}
		z.ClosePath()
	}
	z.Draw(p.dst, p.box, image.NewUniform(p.col), image.Point{})
}

func (p *pen) circle(cx, cy, r float64) {
	p.fill(arcPoints(cx, cy, r, 0, 360)...)
}

// stroke draws a line of width w through the points, with round ends.
func (p *pen) stroke(w float64, pts ...[2]float64) {
	p.fillPolys(strokeOutline(w, pts))
}

func (p *pen) arc(cx, cy, r, a0, a1, w float64) {
	p.stroke(w, arcPoints(cx, cy, r, a0, a1)...)
}

// arcPoints are points of the circle from angle a0 to a1 (degrees,
// clockwise on the screen from the right).
func arcPoints(cx, cy, r, a0, a1 float64) [][2]float64 {
	n := max(int(math.Abs(a1-a0)/6), 2)
	pts := make([][2]float64, 0, n+1)
	for i := 0; i <= n; i++ {
		a := (a0 + (a1-a0)*float64(i)/float64(n)) * math.Pi / 180
		pts = append(pts, [2]float64{cx + r*math.Cos(a), cy + r*math.Sin(a)})
	}
	return pts
}

// strokeOutline is the outline of a polyline of width w: one side, a round
// end, the other side back, a round end.
func strokeOutline(w float64, pts [][2]float64) [][2]float64 {
	if len(pts) < 2 {
		return nil
	}
	h := w / 2
	normal := func(a, b [2]float64) [2]float64 {
		dx, dy := b[0]-a[0], b[1]-a[1]
		l := math.Hypot(dx, dy)
		if l == 0 {
			return [2]float64{0, 0}
		}
		return [2]float64{-dy / l, dx / l}
	}
	n := len(pts)
	side := make([][2]float64, n) // the offset at each point, mitred
	for i := range pts {
		var nm [2]float64
		switch i {
		case 0:
			nm = normal(pts[0], pts[1])
		case n - 1:
			nm = normal(pts[n-2], pts[n-1])
		default:
			a, b := normal(pts[i-1], pts[i]), normal(pts[i], pts[i+1])
			nm = [2]float64{a[0] + b[0], a[1] + b[1]}
			l := math.Hypot(nm[0], nm[1])
			if l < 1e-6 {
				nm = a
			} else {
				nm = [2]float64{nm[0] / l, nm[1] / l}
				// The mitre's length, at most twice the half width.
				cos := nm[0]*a[0] + nm[1]*a[1]
				s := 1 / math.Max(cos, 0.5)
				nm = [2]float64{nm[0] * s, nm[1] * s}
			}
		}
		side[i] = [2]float64{nm[0] * h, nm[1] * h}
	}
	var out [][2]float64
	for i := range pts {
		out = append(out, [2]float64{pts[i][0] + side[i][0], pts[i][1] + side[i][1]})
	}
	cap := func(c, nm [2]float64) {
		a := math.Atan2(nm[1], nm[0]) * 180 / math.Pi
		out = append(out, arcPoints(c[0], c[1], h, a, a-180)[1:]...) // through the way ahead
	}
	cap(pts[n-1], side[n-1])
	for i := n - 1; i >= 0; i-- {
		out = append(out, [2]float64{pts[i][0] - side[i][0], pts[i][1] - side[i][1]})
	}
	cap(pts[0], [2]float64{-side[0][0], -side[0][1]})
	return out
}

// toolbarItem is a button of the toolbar: a hardware key (pressed for as
// long as the mouse's button is) or an action of the viewer's.
type toolbarItem struct {
	tip  string
	key  uint16
	do   func(*view)
	icon func(*pen)
	red  bool
}

// The toolbar's buttons, as on macOS: the hardware keys, turning the
// device, the navigation keys, the location's map, what devices the device
// has, and Shut Down.
var toolbarItems = []toolbarItem{
	{tip: "Power (Ctrl+Shift+P; hold for its menu)", key: KeyPower, icon: iconPower},
	{tip: "Volume Up (Ctrl+Shift+Up)", key: KeyVolumeUp, icon: func(p *pen) {
		iconSpeaker(p)
		p.stroke(2, [2]float64{15, 12}, [2]float64{21, 12})
		p.stroke(2, [2]float64{18, 9}, [2]float64{18, 15})
	}},
	{tip: "Volume Down (Ctrl+Shift+Down)", key: KeyVolumeDown, icon: func(p *pen) { iconSpeaker(p); p.stroke(2, [2]float64{15, 12}, [2]float64{21, 12}) }},
	{tip: "Rotate Left (Ctrl+Shift+Left)", do: func(v *view) { v.rotate(1) }, icon: func(p *pen) { iconRotate(p, true) }},
	{tip: "Rotate Right (Ctrl+Shift+Right)", do: func(v *view) { v.rotate(-1) }, icon: func(p *pen) { iconRotate(p, false) }},
	{tip: "Back (Ctrl+Shift+Backspace)", key: KeyBack, icon: func(p *pen) { p.fill([2]float64{16, 5}, [2]float64{16, 19}, [2]float64{6, 12}) }},
	{tip: "Home (Ctrl+Shift+H)", key: KeyHome, icon: func(p *pen) { p.circle(12, 12, 6.5) }},
	{tip: "Overview (Ctrl+Shift+O)", key: KeyAppSelect, icon: func(p *pen) { p.fill([2]float64{6, 6}, [2]float64{18, 6}, [2]float64{18, 18}, [2]float64{6, 18}) }},
	{tip: "Location (Ctrl+Shift+L): the map, in the browser", do: func(v *view) { v.openMap() }, icon: iconPin},
	{tip: "Devices (Ctrl+Shift+I)", do: func(v *view) { v.showDevices() }, icon: iconInfo},
	{tip: "Shut Down", do: func(v *view) { v.askShutdown() }, icon: iconShutDown, red: true},
}

// iconPin is a map's pin.
func iconPin(p *pen) {
	var pts [][2]float64
	pts = append(pts, arcPoints(12, 9.5, 6.5, 150, 390)...)
	pts = append(pts, [2]float64{12, 21.5})
	p.fill(pts...)
	col := p.col
	p.col = colToolbar
	p.circle(12, 9.5, 2.5)
	p.col = col
}

// iconInfo is an i in a ring.
func iconInfo(p *pen) {
	p.arc(12, 12, 8.5, 0, 360, 2)
	p.circle(12, 7.8, 1.4)
	p.stroke(2.2, [2]float64{12, 10.8}, [2]float64{12, 17})
}

func iconPower(p *pen) {
	p.arc(12, 13, 7.5, -50, 230, 2.2)
	p.stroke(2.2, [2]float64{12, 3.5}, [2]float64{12, 11})
}

func iconSpeaker(p *pen) {
	p.fill([2]float64{3, 9}, [2]float64{7, 9}, [2]float64{12, 4.5}, [2]float64{12, 19.5}, [2]float64{7, 15}, [2]float64{3, 15})
}

// iconRotate is an arrow around, counterclockwise for left.
func iconRotate(p *pen, left bool) {
	m := func(x, y float64) [2]float64 {
		if left {
			return [2]float64{24 - x, y}
		}
		return [2]float64{x, y}
	}
	var pts [][2]float64
	for _, q := range arcPoints(12, 12.5, 7, 130, 360) {
		pts = append(pts, m(q[0], q[1]))
	}
	p.stroke(2, pts...)
	// The head at the end, pointing down (along the circle).
	p.fill(m(15.5, 11), m(22.5, 11), m(19, 15.5))
}

func iconShutDown(p *pen) {
	var oct [][2]float64
	for i := range 8 {
		a := (22.5 + 45*float64(i)) * math.Pi / 180
		oct = append(oct, [2]float64{12 + 9*math.Cos(a), 12 + 9*math.Sin(a)})
	}
	p.fill(oct...)
	col := p.col
	p.col = colToolbar
	p.stroke(2.2, [2]float64{8.5, 8.5}, [2]float64{15.5, 15.5})
	p.stroke(2.2, [2]float64{15.5, 8.5}, [2]float64{8.5, 15.5})
	p.col = col
}
