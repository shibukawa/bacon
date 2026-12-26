package container

// The host's camera and microphone through the server: on Windows, the
// container's process (its restricted token) may not open them, as it may not
// ask where the computer is (location.go). bacon serve opens them, and the
// container reads them through a tunnel (shim.DialCamera, shim.DialMic).
//
// A connection starts with a request, a line of JSON, which the server answers
// with a line of JSON. After an answer to "open" without an error come chunks:
// a little-endian uint32 n, then n bytes (a JPEG frame, or float32 samples);
// with chunkErr set in n, the rest of n is the length of an error's text, the
// last chunk. The camera's server sends a frame for each byte that the
// container writes, so that it encodes no frame nobody takes.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"math"
	"net"
	"path"
	"strings"
	"time"

	"github.com/shibukawa/hwcamera"

	"github.com/shibukawa/bacon/internal/audio"
	"github.com/shibukawa/bacon/internal/kernel"
)

// IsCameraDevice reports whether p, a --device, is a camera (/dev/videoN).
func IsCameraDevice(p string) bool {
	p = path.Clean(p)
	return len(p) == len("/dev/video0") && strings.HasPrefix(p, "/dev/video") && p[len(p)-1] >= '0' && p[len(p)-1] <= '7'
}

// IsMicDevice reports whether p, a --device, brings the microphone.
func IsMicDevice(p string) bool {
	switch path.Clean(p) {
	case "/dev/snd", "/dev/snd/pcmC0D0c":
		return true
	}
	return false
}

type mediaRequest struct {
	Op       string  // "info" or "open"
	ID       string  `json:",omitempty"` // the camera's
	W, H     int     `json:",omitempty"`
	Rate     float64 `json:",omitempty"` // frames, or samples a second
	Channels int     `json:",omitempty"`
}

type mediaReply struct {
	Err        string             `json:",omitempty"`
	Permission bool               `json:",omitempty"` // the host does not allow it
	Camera     *kernel.CameraInfo `json:",omitempty"`
	Mics       []string           `json:",omitempty"`
}

const (
	chunkErr = 1 << 31
	maxChunk = 16 << 20
)

const mediaInfoTimeout = 5 * time.Second

// What the server opens; tests replace them.
var (
	servedCamera     = kernel.HostCamera
	openServedCamera = func(ctx context.Context, id string, w, h int, rate float64) (servedFrames, error) {
		return hwcamera.Open(ctx, id, hwcamera.WithSize(w, h), hwcamera.WithFrameRate(rate), hwcamera.WithFormat(hwcamera.NV12))
	}
	servedMic audio.MicHost = audio.HostMic{}
)

// servedFrames is an open camera of the host.
type servedFrames interface {
	Read(ctx context.Context) (*hwcamera.Frame, error)
	Close() error
}

func writeLine(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

func readLine(r *bufio.Reader, v any) error {
	b, err := r.ReadBytes('\n')
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// writeChunk sends data, or the error err.
func writeChunk(w io.Writer, buf *[]byte, data []byte, err error) error {
	n := uint32(len(data))
	if err != nil {
		data = []byte(err.Error())
		n = uint32(len(data)) | chunkErr
	}
	b := binary.LittleEndian.AppendUint32((*buf)[:0], n)
	b = append(b, data...)
	*buf = b
	_, werr := w.Write(b)
	return werr
}

// readChunk reads the next chunk into buf.
func readChunk(r *bufio.Reader, buf []byte) ([]byte, error) {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(head[:])
	failed := n&chunkErr != 0
	n &^= chunkErr
	if n > maxChunk {
		return nil, errors.New("a chunk too large")
	}
	if cap(buf) < int(n) {
		buf = make([]byte, n)
	}
	buf = buf[:n]
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	if failed {
		return nil, errors.New(string(buf))
	}
	return buf, nil
}

// serveMedia reads the request of c, and cancels ctx once c ends: then the
// camera or the microphone stops. asks, if not nil, gets each byte after the
// request.
func serveMedia(c net.Conn, asks chan<- struct{}) (context.Context, context.CancelFunc, mediaRequest, bool) {
	r := bufio.NewReader(c)
	var req mediaRequest
	if err := readLine(r, &req); err != nil {
		return nil, nil, req, false
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		defer cancel()
		for {
			if _, err := r.ReadByte(); err != nil {
				return
			}
			if asks != nil {
				select {
				case asks <- struct{}{}:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return ctx, cancel, req, true
}

// ServeCamera answers a container for the host's camera (kernel.HostCamera).
func ServeCamera(c net.Conn) {
	defer c.Close()
	asks := make(chan struct{})
	ctx, cancel, req, ok := serveMedia(c, asks)
	if !ok {
		return
	}
	defer cancel()
	switch req.Op {
	case "info":
		ictx, icancel := context.WithTimeout(ctx, mediaInfoTimeout)
		info, ok := servedCamera(ictx)
		icancel()
		var rep mediaReply
		if ok {
			rep.Camera = &info
		}
		writeLine(c, rep)
	case "open":
		cam, err := openServedCamera(ctx, req.ID, req.W, req.H, req.Rate)
		if err != nil {
			writeLine(c, mediaReply{Err: err.Error(), Permission: errors.Is(err, hwcamera.ErrPermission)})
			return
		}
		defer cam.Close()
		if writeLine(c, mediaReply{}) != nil {
			return
		}
		img := &image.YCbCr{SubsampleRatio: image.YCbCrSubsampleRatio420}
		var out bytes.Buffer
		var buf []byte
		for {
			select {
			case <-asks:
			case <-ctx.Done():
				return
			}
			fr, err := cam.Read(ctx)
			if err != nil {
				if ctx.Err() == nil {
					writeChunk(c, &buf, nil, err)
				}
				return
			}
			out.Reset()
			err = kernel.CameraJPEG(&out, img, fr)
			fr.Release()
			if err != nil {
				writeChunk(c, &buf, nil, err)
				return
			}
			if writeChunk(c, &buf, out.Bytes(), nil) != nil {
				return
			}
		}
	}
}

// ServeMic answers a container for the host's microphone.
func ServeMic(c net.Conn) {
	defer c.Close()
	ctx, cancel, req, ok := serveMedia(c, nil)
	if !ok {
		return
	}
	defer cancel()
	switch req.Op {
	case "info":
		ictx, icancel := context.WithTimeout(ctx, mediaInfoTimeout)
		mics := servedMic.Microphones(ictx)
		icancel()
		writeLine(c, mediaReply{Mics: mics})
	case "open":
		src, err := servedMic.Open(ctx, int(req.Rate), req.Channels)
		if err != nil {
			writeLine(c, mediaReply{Err: err.Error(), Permission: errors.Is(err, audio.ErrMicPermission)})
			return
		}
		defer src.Close()
		if writeLine(c, mediaReply{}) != nil {
			return
		}
		var data, buf []byte
		for {
			s, err := src.Read(ctx)
			if err != nil {
				if ctx.Err() == nil {
					writeChunk(c, &buf, nil, err)
				}
				return
			}
			data = data[:0]
			for _, v := range s {
				data = binary.LittleEndian.AppendUint32(data, math.Float32bits(v))
			}
			if writeChunk(c, &buf, data, nil) != nil {
				return
			}
		}
	}
}

// mediaDial connects to the server through dial (Spec.CameraDial,
// Spec.MicDial) and asks req. The connection ends with ctx.
func mediaDial(ctx context.Context, dial func(net.Conn), req mediaRequest) (net.Conn, *bufio.Reader, func() bool, error) {
	ours, theirs := net.Pipe()
	go dial(theirs)
	stop := context.AfterFunc(ctx, func() { ours.Close() })
	fail := func(err error) (net.Conn, *bufio.Reader, func() bool, error) {
		stop()
		ours.Close()
		if ctx.Err() != nil {
			return nil, nil, nil, ctx.Err()
		}
		return nil, nil, nil, fmt.Errorf("from bacon serve: %w", err)
	}
	if err := writeLine(ours, req); err != nil {
		return fail(err)
	}
	r := bufio.NewReader(ours)
	var rep mediaReply
	if err := readLine(r, &rep); err != nil {
		return fail(err)
	}
	if rep.Err != "" {
		stop()
		ours.Close()
		if rep.Permission {
			return nil, nil, nil, fmt.Errorf("%w: %s", errPermission(req), rep.Err)
		}
		return nil, nil, nil, errors.New(rep.Err)
	}
	return &replied{ours, rep}, r, stop, nil
}

// replied is a connection with the server's answer.
type replied struct {
	net.Conn
	rep mediaReply
}

func errPermission(req mediaRequest) error {
	if req.ID != "" {
		return hwcamera.ErrPermission
	}
	return audio.ErrMicPermission
}

// cameraThrough is kernel.CameraHost through the server.
type cameraThrough struct{ dial func(net.Conn) }

func (h cameraThrough) Camera(ctx context.Context) (kernel.CameraInfo, bool, error) {
	c, _, stop, err := mediaDial(ctx, h.dial, mediaRequest{Op: "info"})
	if err != nil {
		return kernel.CameraInfo{}, false, err
	}
	stop()
	c.Close()
	info := c.(*replied).rep.Camera
	if info == nil {
		return kernel.CameraInfo{}, false, nil
	}
	return *info, true, nil
}

func (h cameraThrough) Open(ctx context.Context, id string, w, hh int, rate float64) (kernel.JPEGCamera, error) {
	c, r, stop, err := mediaDial(ctx, h.dial, mediaRequest{Op: "open", ID: id, W: w, H: hh, Rate: rate})
	if err != nil {
		return nil, err
	}
	cam := &remoteCamera{c: c, r: r, stop: stop}
	if err := cam.ask(); err != nil { // the first frame
		cam.Close()
		return nil, err
	}
	return cam, nil
}

type remoteCamera struct {
	c    net.Conn
	r    *bufio.Reader
	stop func() bool
	buf  []byte
}

func (c *remoteCamera) ask() error {
	_, err := c.c.Write([]byte{1})
	return err
}

// Next takes the frame asked for, and asks for the next one while the caller
// uses this one.
func (c *remoteCamera) Next(ctx context.Context, out *bytes.Buffer) error {
	b, err := readChunk(c.r, c.buf)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	c.buf = b
	out.Write(b)
	return c.ask()
}

func (c *remoteCamera) Close() error {
	c.stop()
	return c.c.Close()
}

// micThrough is audio.MicHost through the server.
type micThrough struct{ dial func(net.Conn) }

func (h micThrough) Microphones(ctx context.Context) []string {
	c, _, stop, err := mediaDial(ctx, h.dial, mediaRequest{Op: "info"})
	if err != nil {
		return nil
	}
	stop()
	c.Close()
	return c.(*replied).rep.Mics
}

func (h micThrough) Open(ctx context.Context, rate, channels int) (audio.MicSource, error) {
	c, r, stop, err := mediaDial(ctx, h.dial, mediaRequest{Op: "open", Rate: float64(rate), Channels: channels})
	if err != nil {
		return nil, err
	}
	return &remoteMic{c: c, r: r, stop: stop}, nil
}

type remoteMic struct {
	c    net.Conn
	r    *bufio.Reader
	stop func() bool
	buf  []byte
	out  []float32
}

func (m *remoteMic) Read(ctx context.Context) ([]float32, error) {
	b, err := readChunk(m.r, m.buf)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	m.buf = b
	m.out = m.out[:0]
	for i := 0; i+4 <= len(b); i += 4 {
		m.out = append(m.out, math.Float32frombits(binary.LittleEndian.Uint32(b[i:])))
	}
	return m.out, nil
}

func (m *remoteMic) Close() error {
	m.stop()
	return m.c.Close()
}
