package androidfs

import "errors"

var errLZ4 = errors.New("lz4: corrupt block")

// lz4Decode decompresses an LZ4 block (no frame) into dst, and stops when
// dst is full: EROFS decompresses a physical cluster only as far as its
// extent goes. It returns how much of dst it filled.
func lz4Decode(dst, src []byte) (int, error) {
	d, s := 0, 0
	for s < len(src) && d < len(dst) {
		tok := src[s]
		s++
		lit := int(tok >> 4)
		if lit == 15 {
			for {
				if s >= len(src) {
					return d, errLZ4
				}
				c := src[s]
				s++
				lit += int(c)
				if c != 255 {
					break
				}
			}
		}
		if s+lit > len(src) {
			return d, errLZ4
		}
		n := copy(dst[d:], src[s:s+lit])
		d += n
		s += lit
		if d >= len(dst) || s >= len(src) {
			break // the last sequence has no match
		}
		if s+2 > len(src) {
			return d, errLZ4
		}
		off := int(src[s]) | int(src[s+1])<<8
		s += 2
		if off == 0 || off > d {
			return d, errLZ4
		}
		ml := int(tok&15) + 4
		if tok&15 == 15 {
			for {
				if s >= len(src) {
					return d, errLZ4
				}
				c := src[s]
				s++
				ml += int(c)
				if c != 255 {
					break
				}
			}
		}
		for i := 0; i < ml && d < len(dst); i++ { // overlapping copies byte by byte
			dst[d] = dst[d-off]
			d++
		}
	}
	return d, nil
}
