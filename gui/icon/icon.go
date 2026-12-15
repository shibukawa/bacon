// Package icon draws the icons of the tray app: a burger stuffed with strips
// of bacon, in the manner of a cartoon with outlines. A strip of bacon is a
// container; the app, which holds them all, is the burger. They are drawn
// rather than kept as image files, so that what the repository has is what
// makes them.
package icon

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
)

var (
	background = color.NRGBA{0xF7, 0xEB, 0xDA, 0xFF} // cream
	outline    = color.NRGBA{0x6B, 0x33, 0x1E, 0xFF}
	bunLight   = color.NRGBA{0xF4, 0xC2, 0x7E, 0xFF}
	bun        = color.NRGBA{0xE8, 0xA4, 0x5C, 0xFF}
	bunCut     = color.NRGBA{0xF6, 0xD3, 0x9A, 0xFF}
	sesame     = color.NRGBA{0xFD, 0xF3, 0xDC, 0xFF}
	meat       = color.NRGBA{0xC2, 0x4A, 0x36, 0xFF}
	meatDark   = color.NRGBA{0x96, 0x33, 0x25, 0xFF}
	fat        = color.NRGBA{0xF1, 0xA8, 0x8E, 0xFF}
	lettuce    = color.NRGBA{0x7C, 0xC0, 0x4A, 0xFF}
	cheese     = color.NRGBA{0xF7, 0xC1, 0x3C, 0xFF}
)

// A layer is one thing of the burger: how far a point is outside it (below 0
// inside), and its color there.
type layer struct {
	dist  func(x, y float64) float64
	paint func(x, y float64) color.NRGBA
	// plain is the color of a template: false leaves the inside out, as for
	// sesame.
	plain bool
	// box bounds the layer: x0, y0, x1, y1.
	box  [4]float64
	bare bool // without an outline
}

// strips places the strips of bacon: x, y and a turn of each, from the back
// to the front.
var strips = [][3]float64{
	{0.3, 0.5, 0.12}, {0.7, 0.49, -0.1},
	{0.5, 0.59, 0.06},
	{0.31, 0.68, -0.1}, {0.69, 0.69, 0.12},
}

// burger lays out the burger in a box of 1×1, y going down. A plain one
// has only the buns and the bacon, for small icons.
func burger(plain bool) []layer {
	var ls []layer
	solid := func(c color.NRGBA) func(x, y float64) color.NRGBA {
		return func(x, y float64) color.NRGBA { return c }
	}
	// The bottom bun, with its cut side on top.
	ls = append(ls, layer{
		dist: func(x, y float64) float64 { return roundRect(x, y, 0.2, 0.73, 0.8, 0.91, 0.07) },
		paint: func(x, y float64) color.NRGBA {
			if y < 0.765 {
				return bunCut
			}
			return bun
		},
		plain: true,
		box:   [4]float64{0.2, 0.73, 0.8, 0.91},
	})
	// The bacon, each strip a little askew and sticking out of the buns.
	for i, p := range strips {
		ls = append(ls, strip(p[0], p[1], 0.44, 0.13, p[2], float64(i)*2.1))
	}
	// Lettuce and cheese, peeking out under the top bun.
	if !plain {
		ls = append(ls, layer{
			dist: func(x, y float64) float64 {
				d := math.Inf(1)
				for i := range 7 {
					cx := 0.13 + 0.05*float64(i)
					d = math.Min(d, math.Hypot(x-cx, y-0.44-0.012*float64(i%2))-0.045)
				}
				return math.Max(d, y-0.5)
			},
			paint: solid(lettuce), plain: true,
			box: [4]float64{0.08, 0.39, 0.48, 0.5},
		})
		ls = append(ls, layer{
			dist: func(x, y float64) float64 {
				return polygon(x, y, [][2]float64{{0.48, 0.39}, {0.86, 0.39}, {0.83, 0.47}, {0.68, 0.5}, {0.6, 0.57}, {0.54, 0.48}})
			},
			paint: solid(cheese), plain: true,
			box: [4]float64{0.48, 0.39, 0.86, 0.57},
		})
	}
	// The top bun: a dome on a band, lighter at the cut below and where the
	// light falls, with sesame.
	dome := func(x, y float64) float64 {
		d := ellipse(x, y, 0.5, 0.33, 0.34, 0.25)
		if y > 0.33 {
			d = math.Inf(1)
		}
		return math.Min(d, roundRect(x, y, 0.16, 0.27, 0.84, 0.44, 0.07))
	}
	ls = append(ls, layer{
		dist: dome,
		paint: func(x, y float64) color.NRGBA {
			switch {
			case y > 0.41:
				return bunCut
			case ellipse(x, y, 0.4, 0.17, 0.14, 0.07) < 0:
				return bunLight
			}
			return bun
		},
		plain: true,
		box:   [4]float64{0.16, 0.08, 0.84, 0.44},
	})
	if plain {
		return ls
	}
	for _, s := range seeds() {
		c, sn := math.Cos(s[2]), math.Sin(s[2])
		ls = append(ls, layer{
			dist: func(x, y float64) float64 {
				u, v := (x-s[0])*c+(y-s[1])*sn, -(x-s[0])*sn+(y-s[1])*c
				return ellipse(u, v, 0, 0, 0.02, 0.011)
			},
			paint: solid(sesame),
			box:   [4]float64{s[0] - 0.02, s[1] - 0.02, s[0] + 0.02, s[1] + 0.02},
			bare:  true,
		})
	}
	return ls
}

// seeds places the sesame on the dome: x, y and a turn, scattered evenly.
func seeds() [][3]float64 {
	var ss [][3]float64
	seed := uint32(7)
	rnd := func() float64 {
		seed = seed*1664525 + 1013904223
		return float64(seed>>8) / (1 << 24)
	}
	for try := 0; len(ss) < 18 && try < 5000; try++ {
		x, y := 0.2+0.6*rnd(), 0.1+0.26*rnd()
		if ellipse(x, y, 0.5, 0.33, 0.3, 0.21) > -0.01 || y > 0.37 {
			continue
		}
		ok := true
		for _, s := range ss {
			if math.Hypot(x-s[0], y-s[1]) < 0.07 {
				ok = false
			}
		}
		if ok {
			ss = append(ss, [3]float64{x, y, (x - 0.5) * 2.5})
		}
	}
	return ss
}

// strip is a strip of bacon centered at (cx, cy), length long and width
// wide, turned by angle: straight, with the edges frilled as fried bacon's
// are.
func strip(cx, cy, long, wide, angle, phase float64) layer {
	c, sn := math.Cos(angle), math.Sin(angle)
	frame := func(x, y float64) (s, t float64) {
		return (x-cx)*c + (y-cy)*sn, -(x-cx)*sn + (y-cy)*c
	}
	reach := long/2 + wide
	return layer{
		dist: func(x, y float64) float64 {
			s, t := frame(x, y)
			edge := 0.009 * math.Sin(s/long*2*math.Pi*4+phase+math.Copysign(1.3, t))
			ends := math.Abs(s) - long/2 + 0.008*math.Sin(t/wide*2*math.Pi*1.5+phase)
			return math.Max(math.Abs(t)-wide/2-edge, ends)
		},
		box: [4]float64{cx - reach, cy - reach, cx + reach, cy + reach},
		paint: func(x, y float64) color.NRGBA {
			_, t := frame(x, y)
			v := t / (wide / 2)
			switch {
			case math.Abs(v+0.25) < 0.17, math.Abs(v-0.45) < 0.1:
				return fat
			case math.Abs(v) > 0.72:
				return meatDark
			}
			return meat
		},
		plain: true,
	}
}

// draw renders the layers into a box at (x0, y0) of the given size, with
// outlines stroke wide; template draws in black only, with the outlines
// left out, for macOS to color.
func draw(img *image.NRGBA, ls []layer, x0, y0, size, stroke float64, template bool, bg *color.NRGBA) {
	b := img.Bounds()
	for py := b.Min.Y; py < b.Max.Y; py++ {
		for px := b.Min.X; px < b.Max.X; px++ {
			c := sample(px, py, func(x, y float64) color.NRGBA {
				u, v := (x-x0)/size, (y-y0)/size
				for i := len(ls) - 1; i >= 0; i-- {
					if b := ls[i].box; u < b[0]-stroke || u > b[2]+stroke || v < b[1]-stroke || v > b[3]+stroke {
						continue
					}
					d := ls[i].dist(u, v)
					switch {
					case d < 0 && template && !ls[i].plain:
						return color.NRGBA{}
					case d < 0 && template:
						return color.NRGBA{0, 0, 0, 0xFF}
					case d < 0:
						return ls[i].paint(u, v)
					case ls[i].bare:
						continue
					case d < stroke && template:
						return color.NRGBA{}
					case d < stroke:
						return outline
					}
				}
				if bg != nil {
					return *bg
				}
				return color.NRGBA{}
			})
			if c.A != 0 {
				img.SetNRGBA(px, py, c)
			}
		}
	}
}

// App returns the icon of the app as PNG: the burger on a rounded square.
func App(size int) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	s := float64(size)
	r, m := 0.22*s, 0.06*s // corner radius, and margin as icons of macOS have
	for py := range size {
		for px := range size {
			img.SetNRGBA(px, py, sample(px, py, func(x, y float64) color.NRGBA {
				if inRounded(x, y, m, s-m, r) {
					return background
				}
				return color.NRGBA{}
			}))
		}
	}
	// Outlines get thicker, not thinner, in small icons, to stay seen.
	stroke := math.Max(0.012, 1.2/s/0.8)
	draw(img, burger(false), 0.1*s, 0.1*s, 0.8*s, stroke, false, nil)
	return encode(img)
}

// Tray returns the icon of the tray as PNG. A template is black, with the
// outlines left out; otherwise it has the colors. Both have only the buns
// and the bacon.
func Tray(size int, template bool) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	s := float64(size)
	draw(img, burger(true), 0, 0, s, math.Max(0.03, 1.5/s), template, nil)
	return encode(img)
}

func ellipse(x, y, cx, cy, rx, ry float64) float64 {
	return (math.Hypot((x-cx)/rx, (y-cy)/ry) - 1) * math.Min(rx, ry)
}

func roundRect(x, y, x0, y0, x1, y1, r float64) float64 {
	dx := math.Max(math.Abs(x-(x0+x1)/2)-((x1-x0)/2-r), 0)
	dy := math.Max(math.Abs(y-(y0+y1)/2)-((y1-y0)/2-r), 0)
	inside := math.Min(math.Max(math.Abs(x-(x0+x1)/2)-((x1-x0)/2-r), math.Abs(y-(y0+y1)/2)-((y1-y0)/2-r)), 0)
	return math.Hypot(dx, dy) + inside - r
}

// polygon is the distance to a polygon, below 0 inside.
func polygon(x, y float64, p [][2]float64) float64 {
	d := math.Inf(1)
	in := false
	for i, j := 0, len(p)-1; i < len(p); j, i = i, i+1 {
		ax, ay, bx, by := p[j][0], p[j][1], p[i][0], p[i][1]
		ex, ey := bx-ax, by-ay
		h := math.Max(0, math.Min(1, ((x-ax)*ex+(y-ay)*ey)/(ex*ex+ey*ey)))
		d = math.Min(d, math.Hypot(x-ax-ex*h, y-ay-ey*h))
		if (ay > y) != (by > y) && x < ax+(y-ay)*ex/ey {
			in = !in
		}
	}
	if in {
		return -d
	}
	return d
}

// sample averages f over 4×4 points of a pixel, which keeps edges smooth.
func sample(px, py int, f func(x, y float64) color.NRGBA) color.NRGBA {
	var r, g, b, a float64
	for sy := range 4 {
		for sx := range 4 {
			c := f(float64(px)+(float64(sx)+0.5)/4, float64(py)+(float64(sy)+0.5)/4)
			w := float64(c.A) / 255
			r, g, b, a = r+float64(c.R)*w, g+float64(c.G)*w, b+float64(c.B)*w, a+w
		}
	}
	if a == 0 {
		return color.NRGBA{}
	}
	return color.NRGBA{uint8(r / a), uint8(g / a), uint8(b / a), uint8(255 * a / 16)}
}

func inRounded(x, y, lo, hi, r float64) bool {
	cx := math.Max(lo+r, math.Min(x, hi-r))
	cy := math.Max(lo+r, math.Min(y, hi-r))
	return x >= lo && x <= hi && y >= lo && y <= hi && math.Hypot(x-cx, y-cy) <= r
}

func encode(img image.Image) []byte {
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}
