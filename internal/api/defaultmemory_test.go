package api

import "testing"

func TestDefaultMemory(t *testing.T) {
	for _, c := range []struct{ host, want uint64 }{
		{0, 2 << 30},           // unknown
		{8 << 30, 4 << 30},     // half
		{16 << 30, 8 << 30},    // half, at the cap
		{64 << 30, 8 << 30},    // capped
		{256 << 20, 256 << 20}, // never below the --memory minimum
		// A host whose memory is no multiple of pages (a CI runner's): KVM
		// took no slot of half of it.
		{0x3e6fe3000, 0x1f3600000},
	} {
		if got := defaultMemory(c.host); got != c.want {
			t.Errorf("defaultMemory(%d) = %d, want %d", c.host, got, c.want)
		}
	}
}
