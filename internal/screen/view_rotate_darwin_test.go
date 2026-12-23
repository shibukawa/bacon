//go:build darwin && arm64

package screen

import "testing"

// TestScreenPoint maps the corners of the window to the screen for each
// rotation: turned left, the window's top left is the screen's top right
// (the screen's top is on the left of the window).
func TestScreenPoint(t *testing.T) {
	for _, c := range []struct {
		rot        int
		u, v, x, y float64
	}{
		{Rotation0, 0, 0, 0, 0},
		{Rotation0, 1, 0.5, 1, 0.5},
		{Rotation90, 0, 0, 1, 0},
		{Rotation90, 1, 1, 0, 1},
		{Rotation90, 0, 1, 0, 0},
		{Rotation180, 0, 0, 1, 1},
		{Rotation270, 0, 0, 0, 1},
		{Rotation270, 1, 0, 0, 0},
	} {
		if x, y := screenPoint(c.rot, c.u, c.v); x != c.x || y != c.y {
			t.Errorf("rotation %d, window (%v, %v): screen (%v, %v), want (%v, %v)", c.rot, c.u, c.v, x, y, c.x, c.y)
		}
	}
}
