package api

import "testing"

func TestDefaultMemory(t *testing.T) {
	for _, c := range []struct{ host, want uint64 }{
		{0, 2 << 30},           // unknown
		{8 << 30, 4 << 30},     // half
		{16 << 30, 8 << 30},    // half, at the cap
		{64 << 30, 8 << 30},    // capped
		{256 << 20, 256 << 20}, // never below the --memory minimum
	} {
		if got := defaultMemory(c.host); got != c.want {
			t.Errorf("defaultMemory(%d) = %d, want %d", c.host, got, c.want)
		}
	}
}
