package layerfile

import (
	misa77 "github.com/shibukawa/misa77-go"
)

// methodMisa77 in the header of a file says that its blocks are compressed
// with misa77 (shibukawa/misa77-go), at any of its levels. It is the only
// method; the header has it so that there can be others.
const methodMisa77 = 1

// codec is how new files are written.
type codec struct {
	level int  // of misa77
	shift uint // log2 of the block size
}

// writeCodec: misa77 at level 11, the first of its levels with entropy
// coding. Measured on the layers of debian, alpine and python images, per
// block of 64 KB on an Apple M1:
//
//	              size   uncompress   compress (one core)
//	S2            42%    27 µs        870 MB/s
//	misa77 3      43%     6 µs         70 MB/s
//	misa77 6      35%     7 µs          4 MB/s
//	misa77 11     30%    17 µs         54 MB/s
//	misa77 12     28%    17 µs          8 MB/s
//
// Level 11 is smaller and faster to read than S2
// (klauspost/compress/s2). The levels without entropy coding read faster
// still, but no container was found to notice (reading every file of
// debian takes 243 ms from tars, 243 at level 3, 260 at level 11 and 280
// with S2), and they save no space over S2 until level 6, which compresses
// too slowly. Blocks of 256 KB make files 8% smaller and a page fault wait
// 59 µs.
var writeCodec = codec{level: 11, shift: blockShift}

// encode returns src compressed, in dst if it is long enough, or nil if
// that cannot be done.
func (c codec) encode(dst, src []byte) []byte {
	out, err := misa77.Compress(dst, src, c.level)
	if err != nil {
		return nil
	}
	return out
}

// decode fills dst, which is as long as what src holds must be, and reports
// whether src was that. Nothing past dst is written.
func decode(dst, src []byte) bool {
	dst = dst[:len(dst):len(dst)]
	if n, err := misa77.DecompressedSize(src); err != nil || n != len(dst) {
		return false
	}
	out, err := misa77.Decompress(dst, src)
	if err != nil || len(out) != len(dst) {
		return false
	}
	if len(out) > 0 && &out[0] != &dst[0] {
		copy(dst, out)
	}
	return true
}
