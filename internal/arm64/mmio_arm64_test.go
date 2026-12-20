package arm64

import (
	"encoding/binary"
	"testing"
)

func TestMMIOVectors(t *testing.T) {
	const exitVA = 0xFFFF_FFFF_FFFF_2000
	for _, fast := range []bool{false, true} {
		page := VCPUVectors()
		if fast {
			if err := AddFast(page); err != nil {
				t.Skip(err) // the fast path is arm64 assembly
			}
		}
		if err := MMIOVectors(page, exitVA); err != nil {
			t.Fatal(err)
		}
		le := binary.LittleEndian
		for off := 0; off < PageSize; off += 4 {
			if w := le.Uint32(page[off:]); w&0xFFE0001F == 0xD4000002 {
				t.Errorf("fast=%v: hvc %#x left at %#x", fast, w, off)
			}
		}
		if got := le.Uint64(page[VCPUStubOff+4*38:]); got != exitVA {
			t.Errorf("exit address %#x", got)
		}
		// The lower-EL synchronous entry still leads to the stub.
		entry := VecLowerA64Sync * VectorStride
		if w := le.Uint32(page[entry:]); w>>26 != 0x5 {
			t.Errorf("entry %#x is not a branch", w)
		}
	}
}
