package kernel

import (
	"bytes"
	"context"
	"encoding/binary"
	"image/jpeg"
	"math/rand"
	"testing"
	"time"

	"github.com/shibukawa/hwcamera"

	"github.com/shibukawa/bacon/internal/vm"
)

// camFake gives NV12 frames of one colour, at about 100 a second.
type camFake struct {
	w, h    int
	y, u, v byte
}

func (c *camFake) Read(ctx context.Context) (*hwcamera.Frame, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(10 * time.Millisecond):
	}
	y := bytes.Repeat([]byte{c.y}, c.w*c.h)
	uv := bytes.Repeat([]byte{c.u, c.v}, c.w*c.h/4)
	return &hwcamera.Frame{Width: c.w, Height: c.h, Format: hwcamera.NV12, Planes: [][]byte{y, uv}, Strides: []int{c.w, c.w}}, nil
}

func (c *camFake) Close() error { return nil }

var camTestInfo = camInfo{id: "fake", name: "Fake Camera", facing: "front", modes: []camMode{
	{1280, 720, []float64{30, 15}}, {640, 480, []float64{30}},
}}

func newCamTest(t *testing.T) *camFile {
	pm, err := vm.NewPhysMem(0x4000_0000, 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pm.Close)
	f := &camFile{k: &Kernel{}, phys: pm, cam: camTestInfo, w: 1280, h: 720, rate: 30}
	t.Cleanup(f.Release)
	return f
}

// The ioctls in the order of Android's external camera HAL, and JPEG frames
// of the host's picture in the buffers.
func TestCameraCapture(t *testing.T) {
	var opened [2]int
	orig := openHostCamera
	defer func() { openHostCamera = orig }()
	openHostCamera = func(ctx context.Context, id string, w, h int, rate float64) (camSource, error) {
		opened = [2]int{w, h}
		return &camFake{w: w, h: h, y: 81, u: 90, v: 240}, nil // red
	}
	f := newCamTest(t)
	le := binary.LittleEndian
	do := func(nr uint64, b []byte) {
		t.Helper()
		if err := f.ioctl(nr, b); err != nil {
			t.Fatalf("ioctl %d: %v", nr, err)
		}
	}
	b := make([]byte, 104)
	do(0, b)
	if le.Uint32(b[88:])&1 == 0 || string(b[16:27]) != "Fake Camera" || string(b[48:59]) != "bacon:front" {
		t.Fatalf("QUERYCAP: %q caps %#x", b[16:48], le.Uint32(b[88:]))
	}
	b = make([]byte, 64)
	le.PutUint32(b[4:], camTypeVideo)
	do(2, b)
	if le.Uint32(b[44:]) != camFourccMJPG {
		t.Fatalf("ENUM_FMT: %#x", le.Uint32(b[44:]))
	}
	le.PutUint32(b, 1)
	if f.ioctl(2, b) == nil {
		t.Error("a second format")
	}
	var sizes [][2]uint32
	for i := 0; ; i++ {
		b := make([]byte, 44)
		le.PutUint32(b, uint32(i))
		le.PutUint32(b[4:], camFourccMJPG)
		if f.ioctl(74, b) != nil {
			break
		}
		sizes = append(sizes, [2]uint32{le.Uint32(b[12:]), le.Uint32(b[16:])})
		for j := 0; ; j++ {
			iv := make([]byte, 52)
			le.PutUint32(iv, uint32(j))
			le.PutUint32(iv[4:], camFourccMJPG)
			copy(iv[8:16], b[12:20])
			if f.ioctl(75, iv) != nil {
				if j == 0 {
					t.Errorf("%v: no frame interval", sizes[len(sizes)-1])
				}
				break
			}
		}
	}
	if len(sizes) != 2 || sizes[1] != [2]uint32{640, 480} {
		t.Fatalf("frame sizes %v", sizes)
	}
	b = make([]byte, 208)
	le.PutUint32(b, camTypeVideo)
	le.PutUint32(b[8:], 640)
	le.PutUint32(b[12:], 470)
	le.PutUint32(b[16:], camFourccMJPG)
	do(5, b)
	if le.Uint32(b[8:]) != 640 || le.Uint32(b[12:]) != 480 {
		t.Fatalf("S_FMT gave %dx%d", le.Uint32(b[8:]), le.Uint32(b[12:]))
	}
	b = make([]byte, 204)
	le.PutUint32(b, camTypeVideo)
	le.PutUint32(b[12:], 1)
	le.PutUint32(b[16:], 30)
	do(22, b)
	b = make([]byte, 20)
	le.PutUint32(b, 4)
	le.PutUint32(b[4:], camTypeVideo)
	le.PutUint32(b[8:], memoryMmap)
	do(8, b)
	if le.Uint32(b) != 4 {
		t.Fatalf("REQBUFS gave %d", le.Uint32(b))
	}
	for i := range 4 {
		b := make([]byte, 88)
		le.PutUint32(b, uint32(i))
		le.PutUint32(b[4:], camTypeVideo)
		le.PutUint32(b[60:], memoryMmap)
		do(9, b)
		if got, _, err := f.Mmap(le.Uint64(b[64:]), uint64(le.Uint32(b[72:]))); err != nil || got == nil {
			t.Fatalf("mmap of buffer %d: %v", i, err)
		}
		do(15, b)
	}
	b = make([]byte, 4)
	le.PutUint32(b, camTypeVideo)
	do(18, b)
	for end := time.Now().Add(5 * time.Second); f.Readiness(POLLIN) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no frame")
		}
	}
	if opened != [2]int{640, 480} {
		t.Errorf("the host's camera opened at %v", opened)
	}
	f.mu.Lock()
	buf := f.filled[0]
	data := make([]byte, buf.used)
	buf.mem.ReadAt(data, 0)
	f.mu.Unlock()
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if s := img.Bounds().Size(); s.X != 640 || s.Y != 480 {
		t.Fatalf("a JPEG of %v", s)
	}
	r, g, bl, _ := img.At(320, 240).RGBA()
	if r>>8 < 200 || g>>8 > 60 || bl>>8 > 60 {
		t.Errorf("the middle is %d,%d,%d, not red", r>>8, g>>8, bl>>8)
	}
	f.streamOff()
	if f.Readiness(POLLIN) != 0 {
		t.Error("frames after STREAMOFF")
	}
}

// Nothing in an ioctl's argument may make the host panic.
func TestCameraRandomIoctls(t *testing.T) {
	orig := openHostCamera
	defer func() { openHostCamera = orig }()
	openHostCamera = func(ctx context.Context, id string, w, h int, rate float64) (camSource, error) {
		return &camFake{w: w, h: h}, nil
	}
	f := newCamTest(t)
	r := rand.New(rand.NewSource(1))
	var nrs []uint64
	for nr := range camArgSize {
		if nr != 17 { // DQBUF needs a thread
			nrs = append(nrs, nr)
		}
	}
	small := []uint32{0, 1, 2, 3, camTypeVideo, memoryMmap, camFourccMJPG, 640, 480, 1280, 720, 1 << 31}
	for i := 0; i < 20000; i++ {
		nr := nrs[r.Intn(len(nrs))]
		b := make([]byte, camArgSize[nr])
		if r.Intn(2) == 0 {
			r.Read(b)
		}
		for n := 0; n < 5 && 4*n+4 <= len(b); n++ {
			if r.Intn(3) > 0 {
				binary.LittleEndian.PutUint32(b[4*n:], small[r.Intn(len(small))])
			}
		}
		f.ioctl(nr, b)
		if _, ok := f.mode(f.w, f.h); !ok {
			t.Fatalf("ioctl %d: a size of %dx%d", nr, f.w, f.h)
		}
	}
}

// A camera that the host cannot open (no permission) ends the waits for
// frames with POLLERR, and DQBUF is EIO, not a wait for ever.
func TestCameraDenied(t *testing.T) {
	orig := openHostCamera
	defer func() { openHostCamera = orig }()
	openHostCamera = func(ctx context.Context, id string, w, h int, rate float64) (camSource, error) {
		return nil, hwcamera.ErrPermission
	}
	f := newCamTest(t)
	le := binary.LittleEndian
	b := make([]byte, 20)
	le.PutUint32(b, 2)
	le.PutUint32(b[4:], camTypeVideo)
	le.PutUint32(b[8:], memoryMmap)
	if err := f.ioctl(8, b); err != nil {
		t.Fatal(err)
	}
	b = make([]byte, 4)
	le.PutUint32(b, camTypeVideo)
	if err := f.ioctl(18, b); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); f.Readiness(POLLIN)&POLLERR == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no POLLERR")
		}
	}
}

// camSilent opens and never gives a frame.
type camSilent struct{}

func (camSilent) Read(ctx context.Context) (*hwcamera.Frame, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (camSilent) Close() error { return nil }

// A camera that gives no frame fails after camFirstFrame, as one that does
// not open.
func TestCameraSilent(t *testing.T) {
	orig := openHostCamera
	defer func() { openHostCamera = orig }()
	openHostCamera = func(ctx context.Context, id string, w, h int, rate float64) (camSource, error) {
		return camSilent{}, nil
	}
	f := newCamTest(t)
	le := binary.LittleEndian
	b := make([]byte, 20)
	le.PutUint32(b, 2)
	le.PutUint32(b[4:], camTypeVideo)
	le.PutUint32(b[8:], memoryMmap)
	if err := f.ioctl(8, b); err != nil {
		t.Fatal(err)
	}
	b = make([]byte, 4)
	le.PutUint32(b, camTypeVideo)
	if err := f.ioctl(18, b); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for f.Readiness(POLLIN)&POLLERR == 0 {
		if time.Since(start) > camFirstFrame+5*time.Second {
			t.Fatal("no POLLERR")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if d := time.Since(start); d < camFirstFrame-time.Second {
		t.Errorf("failed after %v", d)
	}
}
