package screen

import "testing"

// TestRotate asks a screen to turn: every viewer is told, the hook sees it,
// and the mode message of a viewer that comes later says it.
func TestRotate(t *testing.T) {
	s := NewServer(DefaultMode)
	var got []int
	s.OnRotate = func(r int) { got = append(got, r) }
	var told [][]int32
	mk := func(i int) *viewer {
		told = append(told, nil)
		return &viewer{send: func(id int32, data []byte, _ *Buffer) error {
			if id == msgRotate {
				told[i] = append(told[i], int32(le.Uint32(data)))
			}
			return nil
		}}
	}
	a, b := mk(0), mk(1)
	s.addViewer(a)
	s.addViewer(b)
	s.received(a, msgRotate, le.AppendUint32(nil, Rotation90))
	if s.Rotation() != Rotation90 || len(got) != 1 || got[0] != Rotation90 {
		t.Fatalf("rotation %d, hook %v", s.Rotation(), got)
	}
	for i := range told {
		if len(told[i]) != 1 || told[i][0] != Rotation90 {
			t.Errorf("viewer %d told %v", i, told[i])
		}
	}
	if d := s.modeData(); len(d) != 20 || le.Uint32(d[16:]) != Rotation90 {
		t.Errorf("mode message %x", d)
	}
}
