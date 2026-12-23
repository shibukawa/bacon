package kernel

import (
	"encoding/binary"
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
)

// TestGenericNetlink asks nlctrl for families: itself it knows, nl80211 it
// does not (no Wi-Fi), and requests to other families fail with ENOENT.
func TestGenericNetlink(t *testing.T) {
	le := binary.LittleEndian
	nl := &netlinkSock{proto: netlinkGeneric, pid: 7}
	getFamily := func(name string) []byte {
		p := append([]byte{3, 1, 0, 0}, rtattr(2, append([]byte(name), 0))...)
		return nlmsg(genlIDCtrl, 0x1, 42, 0, p)
	}
	answer := func(req []byte) []byte {
		nl.genl(req)
		if len(nl.resp) != 1 {
			t.Fatalf("%d answers", len(nl.resp))
		}
		r := nl.resp[0]
		nl.resp = nil
		if le.Uint32(r[8:]) != 42 || le.Uint32(r[12:]) != 7 {
			t.Errorf("seq %d pid %d", le.Uint32(r[8:]), le.Uint32(r[12:]))
		}
		return r
	}
	errno := func(r []byte) int32 {
		if le.Uint16(r[4:]) != nlmsgError {
			t.Fatalf("type %d, not an error", le.Uint16(r[4:]))
		}
		return int32(le.Uint32(r[16:]))
	}

	r := answer(getFamily("nlctrl"))
	if le.Uint16(r[4:]) != genlIDCtrl || r[16] != 1 {
		t.Fatalf("nlctrl: type %d cmd %d", le.Uint16(r[4:]), r[16])
	}
	if a := r[20:]; le.Uint16(a[2:]) != 1 || le.Uint16(a[4:]) != genlIDCtrl {
		t.Errorf("nlctrl: first attribute %x", a[:8])
	}
	if e := errno(answer(getFamily("nl80211"))); e != -int32(ENOENT) {
		t.Errorf("nl80211: %d", e)
	}
	if e := errno(answer(nlmsg(0x1c, 0x5, 42, 0, []byte{1, 0, 0, 0}))); e != -int32(ENOENT) {
		t.Errorf("another family: %d", e)
	}
}
