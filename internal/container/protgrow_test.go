package container

import "testing"

// TestProtGrow runs testdata/protgrow: pages of a PROT_NONE mapping that
// mprotect opens one by one keep what the program stores in them before the
// kernel uses them. With the stub, which maps blocks of four pages, it was
// lost (SQLite with glibc's malloc: "database disk image is malformed").
func TestProtGrow(t *testing.T) {
	runGuestGo(t, "protgrow")
}
