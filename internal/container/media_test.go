package container

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shibukawa/hwcamera"

	"github.com/shibukawa/bacon/internal/audio"
	"github.com/shibukawa/bacon/internal/kernel"
)

type fakeFrames struct {
	w, h   int
	read   atomic.Int32
	closed atomic.Bool
}

func (f *fakeFrames) Read(ctx context.Context) (*hwcamera.Frame, error) {
	f.read.Add(1)
	y := bytes.Repeat([]byte{200}, f.w*f.h)
	uv := bytes.Repeat([]byte{128}, f.w*f.h/2)
	return &hwcamera.Frame{Width: f.w, Height: f.h, Format: hwcamera.NV12, Planes: [][]byte{y, uv}, Strides: []int{f.w, f.w}}, nil
}

func (f *fakeFrames) Close() error { f.closed.Store(true); return nil }

type fakeMic struct{ err error }

func (m fakeMic) Microphones(context.Context) []string { return []string{"Mic"} }

func (m fakeMic) Open(ctx context.Context, rate, channels int) (audio.MicSource, error) {
	if m.err != nil {
		return nil, m.err
	}
	return &fakeMicSource{}, nil
}

type fakeMicSource struct{ n float32 }

func (s *fakeMicSource) Read(ctx context.Context) ([]float32, error) {
	time.Sleep(time.Millisecond)
	s.n++
	return []float32{s.n, -s.n}, nil
}

func (s *fakeMicSource) Close() error { return nil }

func TestCameraThrough(t *testing.T) {
	cam := &fakeFrames{w: 64, h: 48}
	oinfo, oopen := servedCamera, openServedCamera
	defer func() { servedCamera, openServedCamera = oinfo, oopen }()
	servedCamera = func(context.Context) (kernel.CameraInfo, bool) {
		return kernel.CameraInfo{ID: "cam", Name: "Camera", Modes: []kernel.CameraMode{{W: 64, H: 48, Rates: []float64{30}}}}, true
	}
	openServedCamera = func(ctx context.Context, id string, w, h int, rate float64) (servedFrames, error) {
		if id != "cam" || w != 64 || h != 48 {
			t.Errorf("open %s %dx%d", id, w, h)
		}
		return cam, nil
	}
	h := cameraThrough{func(c net.Conn) { go ServeCamera(c) }}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info, ok, err := h.Camera(ctx)
	if err != nil || !ok || info.Name != "Camera" || len(info.Modes) != 1 {
		t.Fatalf("info %+v %v %v", info, ok, err)
	}
	c, err := h.Open(ctx, "cam", 64, 48, 30)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		var out bytes.Buffer
		if err := c.Next(ctx, &out); err != nil {
			t.Fatal(err)
		}
		img, err := jpeg.Decode(&out)
		if err != nil || img.Bounds().Dx() != 64 {
			t.Fatalf("frame: %v", err)
		}
	}
	// One frame asked ahead of the three taken, no more.
	time.Sleep(50 * time.Millisecond)
	if n := cam.read.Load(); n != 4 {
		t.Errorf("%d frames read from the camera, want 4", n)
	}
	c.Close()
	deadline := time.Now().Add(5 * time.Second)
	for !cam.closed.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !cam.closed.Load() {
		t.Error("the server kept the camera open")
	}
}

func TestMicThrough(t *testing.T) {
	orig := servedMic
	defer func() { servedMic = orig }()
	servedMic = fakeMic{}
	h := micThrough{func(c net.Conn) { go ServeMic(c) }}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if m := h.Microphones(ctx); len(m) != 1 || m[0] != "Mic" {
		t.Errorf("microphones %v", m)
	}
	src, err := h.Open(ctx, 48000, 2)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		s, err := src.Read(ctx)
		if err != nil || len(s) != 2 || s[0] != float32(i) || s[1] != -float32(i) {
			t.Fatalf("read %v %v", s, err)
		}
	}
	src.Close()

	servedMic = fakeMic{err: audio.ErrMicPermission}
	if _, err := h.Open(ctx, 48000, 2); !errors.Is(err, audio.ErrMicPermission) {
		t.Errorf("a microphone not allowed: %v", err)
	}
}
