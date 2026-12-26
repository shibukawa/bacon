package kernel

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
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
	{1280, 720, []float64{30, 15}, false}, {640, 480, []float64{30}, false},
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

// A mark at the top middle of the webcam's picture is at the top middle of
// what apps show: the buffer turned 90 degrees clockwise (back) or
// counterclockwise (front).
func TestCameraPortrait(t *testing.T) {
	const w, h = 64, 36
	y := make([]byte, w*h)
	for sy := 0; sy < 3; sy++ {
		for sx := w/2 - 1; sx <= w/2; sx++ {
			y[sy*w+sx] = 255
		}
	}
	uv := bytes.Repeat([]byte{128, 128}, w*h/4)
	fr := &hwcamera.Frame{Width: w, Height: h, Format: hwcamera.NV12, Planes: [][]byte{y, uv}, Strides: []int{w, w}}
	for _, front := range []bool{false, true} {
		img := &image.YCbCr{}
		toDisplay(img, fr, w, h, camTurn(front, 0))
		// The display is h wide and w high; its top middle is (h/2, 0).
		var bx, by int
		if front {
			bx, by = w-1, h/2 // dx = by, dy = w-1-bx
		} else {
			bx, by = 0, h-1-h/2 // dx = h-1-by, dy = bx
		}
		if got := img.Y[by*w+bx]; got != 255 {
			t.Errorf("front %v: the buffer's (%d, %d) is %d, not the mark", front, bx, by, got)
		}
		if got := img.Y[(h-1-by)*w+(w-1-bx)]; got == 255 {
			t.Errorf("front %v: the mark is at the opposite end too", front)
		}
	}
}

// A camera's portrait frame (h by w) is turned whole: its corner is the
// display's corner, nothing is cropped.
func TestCameraPortraitMode(t *testing.T) {
	const w, h = 64, 36 // the mode; the frame is 36 by 64
	y := make([]byte, h*w)
	y[0] = 255 // the frame's top left
	uv := bytes.Repeat([]byte{128, 128}, w*h/4)
	fr := &hwcamera.Frame{Width: h, Height: w, Format: hwcamera.NV12, Planes: [][]byte{y, uv}, Strides: []int{h, h}}
	for _, front := range []bool{false, true} {
		img := &image.YCbCr{}
		toDisplay(img, fr, w, h, camTurn(front, 0))
		// The display's top left (0, 0) is the buffer's (0, h-1) for the
		// back camera, (w-1, 0) for the front one.
		bx, by := 0, h-1
		if front {
			bx, by = w-1, 0
		}
		if got := img.Y[by*w+bx]; got != 255 {
			t.Errorf("front %v: the buffer's (%d, %d) is %d, not the frame's corner", front, bx, by, got)
		}
	}
}

// On its side the device shows the frames as they are (back, turned left)
// or turned over (turned right): the webcam's picture, whole, upright.
func TestCameraLandscape(t *testing.T) {
	const w, h = 64, 36
	y := make([]byte, w*h)
	y[0] = 255 // the picture's top left
	uv := bytes.Repeat([]byte{128, 128}, w*h/4)
	fr := &hwcamera.Frame{Width: w, Height: h, Format: hwcamera.NV12, Planes: [][]byte{y, uv}, Strides: []int{w, w}}
	for _, c := range []struct {
		rot    int
		bx, by int // where the display's top left is in the buffer
	}{{1, 0, 0}, {3, w - 1, h - 1}} {
		if got := camTurn(false, c.rot); got != (1-c.rot)&3 {
			t.Fatalf("turn %d", got)
		}
		img := &image.YCbCr{}
		toDisplay(img, fr, w, h, camTurn(false, c.rot))
		if got := img.Y[c.by*w+c.bx]; got != 255 {
			t.Errorf("rotation %d: the buffer's (%d, %d) is %d, not the corner", c.rot, c.bx, c.by, got)
		}
	}
}
