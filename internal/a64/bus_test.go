package a64

import "unsafe"

// bufBus maps the pages of a host buffer at their host addresses.
type bufBus struct {
	base unsafe.Pointer // page aligned
	n    uintptr
}

func (b bufBus) Walk(va uint64) (unsafe.Pointer, Perm, uint32) {
	p := uintptr(va) &^ (PageSize - 1)
	lo := uintptr(b.base)
	if b.base == nil || p < lo || p >= lo+b.n {
		return nil, 0, FSCTranslation
	}
	return unsafe.Add(b.base, p-lo), PermRead | PermWrite | PermExec, 0
}
