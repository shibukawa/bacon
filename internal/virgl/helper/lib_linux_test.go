//go:build amd64 || arm64

package helper

import "testing"

func TestMapsOffset(t *testing.T) {
	const line = "7f5e10000000-7f5e10009000 rw-s 00001000 00:01 4711                       /memfd:allocation fd (deleted)"
	if off, ok := mapsOffset(line, 0x7f5e10002000, 4711); !ok || off != 0x3000 {
		t.Errorf("%#x, %v", off, ok)
	}
	for _, c := range []struct {
		line    string
		p, inod uint64
	}{
		{line, 0x7f5e10009000, 4711},
		{line, 0x7f5e10002000, 4712},
		{"7f5e10000000-7f5e10009000 rw-p 00001000 00:01 4711 /x", 0x7f5e10002000, 4711},
		{"nonsense", 0, 0},
	} {
		if _, ok := mapsOffset(c.line, c.p, c.inod); ok {
			t.Errorf("%q has %#x of file %d", c.line, c.p, c.inod)
		}
	}
}
