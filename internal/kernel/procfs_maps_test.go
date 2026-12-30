package kernel

import "testing"

// TestMapsLine compares lines of /proc/PID/maps with Linux's (6.x, arm64).
func TestMapsLine(t *testing.T) {
	for _, c := range []struct {
		start, end, off uint64
		perm, name      string
		want            string
	}{
		{0xaab6636ec000, 0xaab66371d000, 0, "r--p", "/system/bin/toybox",
			"aab6636ec000-aab66371d000 r--p 00000000 00:00 0                          /system/bin/toybox\n"},
		{0xff72e278b000, 0xff7337d3e000, 0, "---p", "",
			"ff72e278b000-ff7337d3e000 ---p 00000000 00:00 0 \n"},
		{0x400000, 0x401000, 0x1000, "r-xp", "[vdso]",
			"00400000-00401000 r-xp 00001000 00:00 0                                  [vdso]\n"},
	} {
		if got := mapsLine(c.start, c.end, c.perm, c.off, c.name); got != c.want {
			t.Errorf("mapsLine:\n got %q\nwant %q", got, c.want)
		}
	}
}
