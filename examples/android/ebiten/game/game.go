// Package game is a small Ebitengine game for trying bacon's Android:
// squares bounce around the screen, and each tap (or click) adds one where
// it lands. It logs what happens, which logcat shows under the tag GoLog.
package game

import (
	"fmt"
	"image/color"
	"log"
	"math/rand/v2"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/ebitenutil"
	"github.com/hajimehoshi/ebiten/v2/inpututil"
)

const size = 48

type square struct {
	x, y, vx, vy float64
	c            color.RGBA
}

// Game is the game's state.
type Game struct {
	w, h    int
	squares []square
	pixel   *ebiten.Image
	touches []ebiten.TouchID
	frames  int
}

// New makes a game with a few squares.
func New() *Game {
	g := &Game{w: 360, h: 640, pixel: ebiten.NewImage(1, 1)}
	g.pixel.Fill(color.White)
	for range 5 {
		g.add(float64(rand.IntN(g.w-size)), float64(rand.IntN(g.h-size)))
	}
	return g
}

func (g *Game) add(x, y float64) {
	g.squares = append(g.squares, square{
		x: x, y: y,
		vx: rand.Float64()*6 - 3, vy: rand.Float64()*6 - 3,
		c: color.RGBA{uint8(64 + rand.IntN(192)), uint8(64 + rand.IntN(192)), uint8(64 + rand.IntN(192)), 255},
	})
}

// Update moves the squares and adds one at each new touch or click.
func (g *Game) Update() error {
	if g.frames == 0 {
		log.Printf("first frame: screen %dx%d", g.w, g.h)
	}
	g.frames++
	g.touches = inpututil.AppendJustPressedTouchIDs(g.touches[:0])
	for _, id := range g.touches {
		x, y := ebiten.TouchPosition(id)
		g.add(float64(x)-size/2, float64(y)-size/2)
		log.Printf("touch %d at (%d, %d): %d squares", id, x, y, len(g.squares))
	}
	if inpututil.IsMouseButtonJustPressed(ebiten.MouseButtonLeft) {
		x, y := ebiten.CursorPosition()
		g.add(float64(x)-size/2, float64(y)-size/2)
		log.Printf("click at (%d, %d): %d squares", x, y, len(g.squares))
	}
	for i := range g.squares {
		s := &g.squares[i]
		s.x += s.vx
		s.y += s.vy
		if s.x < 0 || s.x > float64(g.w-size) {
			s.vx = -s.vx
		}
		if s.y < 0 || s.y > float64(g.h-size) {
			s.vy = -s.vy
		}
	}
	return nil
}

// Draw draws the squares and the frame rate.
func (g *Game) Draw(screen *ebiten.Image) {
	screen.Fill(color.RGBA{0x20, 0x20, 0x30, 0xff})
	for _, s := range g.squares {
		op := &ebiten.DrawImageOptions{}
		op.GeoM.Scale(size, size)
		op.GeoM.Translate(s.x, s.y)
		op.ColorScale.ScaleWithColor(s.c)
		screen.DrawImage(g.pixel, op)
	}
	ebitenutil.DebugPrint(screen, fmt.Sprintf("FPS %.1f  TPS %.1f\n%d squares: tap to add",
		ebiten.ActualFPS(), ebiten.ActualTPS(), len(g.squares)))
}

// Layout takes the size it is given, so that the game fills any screen.
func (g *Game) Layout(w, h int) (int, int) {
	if w != g.w || h != g.h {
		log.Printf("layout: %dx%d", w, h)
	}
	g.w, g.h = w, h
	return w, h
}
