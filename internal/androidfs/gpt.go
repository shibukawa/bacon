package androidfs

import (
	"encoding/binary"
	"errors"
	"io"
	"unicode/utf16"
)

// Partition is a part of a disk image: a GPT partition or a partition of a
// super partition.
type Partition struct {
	Name string
	io.ReaderAt
	Size int64
}

// GPT lists the partitions of a GPT disk image (512-byte sectors).
func GPT(r io.ReaderAt) ([]Partition, error) {
	var h [92]byte
	if _, err := r.ReadAt(h[:], 512); err != nil {
		return nil, err
	}
	if string(h[:8]) != "EFI PART" {
		return nil, errors.New("gpt: no GPT header")
	}
	le := binary.LittleEndian
	lba, n, size := int64(le.Uint64(h[72:])), int(le.Uint32(h[80:])), int(le.Uint32(h[84:]))
	if size < 128 || n > 1024 {
		return nil, errors.New("gpt: bad partition entries")
	}
	tbl := make([]byte, n*size)
	if _, err := r.ReadAt(tbl, lba*512); err != nil {
		return nil, err
	}
	var parts []Partition
	for i := 0; i < n; i++ {
		e := tbl[i*size:]
		if allZero(e[:16]) {
			continue
		}
		first, last := int64(le.Uint64(e[32:])), int64(le.Uint64(e[40:]))
		u := make([]uint16, 36)
		for j := range u {
			u[j] = le.Uint16(e[56+2*j:])
		}
		name := string(utf16.Decode(trimZero16(u)))
		sz := (last - first + 1) * 512
		parts = append(parts, Partition{Name: name, ReaderAt: io.NewSectionReader(r, first*512, sz), Size: sz})
	}
	return parts, nil
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func trimZero16(u []uint16) []uint16 {
	for i, c := range u {
		if c == 0 {
			return u[:i]
		}
	}
	return u
}
