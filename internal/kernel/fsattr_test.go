package kernel

import "testing"

// The inode flags and the xflags of struct fsxattr name the same flags.
func TestFsAttrFlags(t *testing.T) {
	for _, fl := range []uint32{0, fsProjinheritFl, fsAttrFlags} {
		x := flagsToX(fl)
		if back, ok := xToFlags(x); !ok || back != fl {
			t.Errorf("flags %#x -> xflags %#x -> %#x %v", fl, x, back, ok)
		}
	}
	if _, ok := xToFlags(0x8); ok { // FS_XFLAG_IMMUTABLE: not taken
		t.Error("immutable taken")
	}
}
