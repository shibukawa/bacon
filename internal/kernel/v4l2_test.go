//go:build windows

package kernel

import (
	"encoding/binary"
	"math/rand"
	"testing"
)

// The argument of an ioctl comes from the container: nothing in it may make
// the host panic.
func TestVideoRandomIoctls(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	var nrs []uint64
	for nr := range vidArgSize {
		switch nr {
		case 9, 15, 17, 18, 71, 72, 73, 89: // need a process, or start the codec
		default:
			nrs = append(nrs, nr)
		}
	}
	for _, enc := range []bool{false, true} {
		f := &vidFile{}
		f.v = newVidM2M(enc, nil, t.Logf, func() {})
		for i := 0; i < 50000; i++ {
			nr := nrs[r.Intn(len(nrs))]
			b := make([]byte, vidArgSize[nr])
			if r.Intn(2) == 0 {
				r.Read(b)
			}
			small := []uint32{0, 1, 2, typeCapture, typeOutput, fourNV12, cidGOP, cidH264Profile, 1 << 31}
			for n := 0; n < 5 && 4*n+4 <= len(b); n++ {
				if r.Intn(3) > 0 {
					binary.LittleEndian.PutUint32(b[4*n:], small[r.Intn(len(small))])
				}
			}
			f.ioctl(nr, b)
			for _, q := range []*vidQueue{&f.v.out, &f.v.cap} {
				if q.w > q.fmt.w || q.h > q.fmt.h || q.fmt.w > 8192 || q.fmt.h > 8192 || q.fmt.size > 1<<27 {
					t.Fatalf("ioctl %d: bad format %+v, visible %dx%d", nr, q.fmt, q.w, q.h)
				}
			}
			f.v.setControl(codecBase+uint32(r.Intn(700)), int32(r.Uint32()), true)
		}
		f.v.close()
	}
}
