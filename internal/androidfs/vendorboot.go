package androidfs

import (
	"encoding/binary"
	"errors"
	"io"
)

// VendorBoot is what bacon takes from a vendor_boot image (version 3 or 4):
// its bootconfig, the boot parameters (androidboot.*).
type VendorBoot struct {
	Bootconfig []byte
}

// ReadVendorBoot reads a vendor_boot.img.
func ReadVendorBoot(r io.ReaderAt) (*VendorBoot, error) {
	le := binary.LittleEndian
	h := make([]byte, 8+20+2048+4+16+16+16)
	if _, err := r.ReadAt(h, 0); err != nil {
		return nil, err
	}
	if string(h[:8]) != "VNDRBOOT" {
		return nil, errors.New("vendor_boot: no VNDRBOOT header")
	}
	ver, page, rsize := le.Uint32(h[8:]), int64(le.Uint32(h[12:])), int64(le.Uint32(h[24:]))
	off := 8 + 20 + 2048 + 4 + 16
	hsize, dtbsize := int64(le.Uint32(h[off:])), int64(le.Uint32(h[off+4:]))
	var tblsize, bootsize int64
	if ver >= 4 {
		tblsize, bootsize = int64(le.Uint32(h[off+16:])), int64(le.Uint32(h[off+28:]))
	}
	up := func(n int64) int64 { return (n + page - 1) / page * page }
	at := up(hsize) + up(rsize) + up(dtbsize) + up(tblsize)
	b := make([]byte, bootsize)
	if _, err := r.ReadAt(b, at); err != nil {
		return nil, err
	}
	return &VendorBoot{Bootconfig: b}, nil
}
