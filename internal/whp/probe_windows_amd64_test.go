package whp

import (
	"encoding/binary"
	"testing"
	"unsafe"
)

// Temporary: finds out which XSAVE features this hypervisor accepts.
func TestProbeSetup(t *testing.T) {
	cap := func(code uint32, n int) []uint64 {
		b := make([]byte, n)
		err := GetCapability(code, b)
		o := []uint64{}
		for i := 0; i < n; i += 8 {
			o = append(o, binary.LittleEndian.Uint64(b[i:]))
		}
		t.Logf("cap %#x = %#x %v", code, o, err)
		return o
	}
	cap(0x1000, 8)
	cap(0x1001, 8)
	have := cap(CapXsaveFeatures, 8)[0]
	cap(0x1006, 24)
	setup := func(name string, set bool, xs, clear uint64) bool {
		p := &Partition{nvp: 1}
		pCreate.Call(uintptr(unsafe.Pointer(&p.h)))
		defer p.Close()
		var n [4]byte
		n[0] = 1
		p.setProp(PropProcessorCount, n[:])
		var b [8]byte
		e0 := p.getProp(PropXsaveFeatures, b[:])
		def := binary.LittleEndian.Uint64(b[:])
		var e1, e2 error
		if set {
			binary.LittleEndian.PutUint64(b[:], xs)
			e1 = p.setProp(PropXsaveFeatures, b[:])
		}
		if clear != 0 {
			p.getProp(PropProcessorFeatures, b[:])
			binary.LittleEndian.PutUint64(b[:], binary.LittleEndian.Uint64(b[:])&^clear)
			e2 = p.setProp(PropProcessorFeatures, b[:])
		}
		r, _, _ := pSetup.Call(p.h)
		err := check("setup", r)
		t.Logf("%-28s xsave=%#x default=%#x get=%v set=%v,%v setup=%v", name, xs, def, e0, e1, e2, err)
		return err == nil && e1 == nil && e2 == nil
	}
	const sup = 1 << 12
	avxFeat := uint64(featXOP | featFMA4 | featF16C)
	setup("default", false, 0, 0)
	setup("all", true, have, 0)
	setup("avx only", true, have&XsaveAVXOnly, 0)
	setup("avx only + supervisor", true, have&(XsaveAVXOnly|sup), 0)
	setup("none", true, 0, avxFeat)
	noAVX := uint64(1<<0 | 1<<1 | 1<<11 | sup | 1<<13)
	setup("no avx", true, have&noAVX, avxFeat)
	setup("no avx, f16c left", true, have&noAVX, 0)
	for i := 0; i < 64; i++ {
		if have>>i&1 != 0 {
			setup("all but one", true, have&^(1<<i), 0)
		}
	}
	for i := 0; i < 64; i++ {
		if add := uint64(1) << i; have&add != 0 && XsaveAVXOnly&add == 0 {
			setup("avx only + one", true, have&(XsaveAVXOnly|add), 0)
		}
	}
}
