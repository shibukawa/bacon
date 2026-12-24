package screen

// screenPoint is where a point of the window (u, v from its top left,
// 0 to 1) is on the screen (0 to 1 from its top left) when the device is
// turned rot quarter turns counterclockwise: then the top of the screen is
// on the left of the window.
func screenPoint(rot int, u, v float64) (x, y float64) {
	switch rot & 3 {
	case Rotation90:
		return 1 - v, u
	case Rotation180:
		return 1 - u, 1 - v
	case Rotation270:
		return v, 1 - u
	}
	return u, v
}
