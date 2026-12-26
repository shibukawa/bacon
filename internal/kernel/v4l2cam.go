package kernel

// The cameras: /dev/video0 and /dev/video1 are the host's camera (hwcamera)
// as Android's back and front ones, each a V4L2 capture device as a USB
// camera's (uvcvideo) is, with motion JPEG frames: what Android's external
// camera HAL takes. A host without a camera has no such device.

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/jpeg"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shibukawa/hwcamera"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vfs"
)

const (
	camMaxCameras = 8           // minors 0 to 7, below the codecs' 10 and 11
	camFourccMJPG = 0x47504a4d  // V4L2_PIX_FMT_MJPEG, "MJPG"
	camTypeVideo  = 1           // V4L2_BUF_TYPE_VIDEO_CAPTURE
	camMaxPixels  = 1920 * 1080 // larger modes cost too much to compress
	camQuality    = 85
	camFirstFrame = 5 * time.Second // a camera that gives no frame by then failed
)

// camMode is a frame size that a camera offers, with its frame rates.
type camMode struct {
	w, h     int
	rates    []float64 // highest first
	portrait bool      // the camera has the mode turned (h by w): it is taken so, uncropped
}

// camInfo is a camera of the host.
type camInfo struct {
	id, name string
	facing   string // back or front: QUERYCAP's bus_info says it (bacon:back)
	modes    []camMode
}

// CameraInfo is the host's camera that bacon gives, with its landscape
// modes of up to 1080p, largest first.
type CameraInfo struct {
	ID, Name string
	Modes    []CameraMode
}

// CameraMode is a frame size, with its frame rates (highest first).
type CameraMode struct {
	W, H     int
	Rates    []float64
	Portrait bool // the camera has it turned too (H by W)
}

// CameraHost has the host's camera, for a process that may not open it
// (Kernel.CameraHost): bacon serve, on Windows.
type CameraHost interface {
	// Camera is HostCamera there; ok is false without one.
	Camera(ctx context.Context) (c CameraInfo, ok bool, err error)
	// Open starts the camera id at a mode of its.
	Open(ctx context.Context, id string, w, h int, rate float64) (JPEGCamera, error)
}

// JPEGCamera gives a camera's frames as JPEG (CameraJPEG).
type JPEGCamera interface {
	// Next puts the next frame into out.
	Next(ctx context.Context, out *bytes.Buffer) error
	Close() error
}

// hostCameras is the host's camera (of host, or else HostCamera), as
// Android's back and front cameras: a phone has both, and apps look for them,
// while a computer has one (its webcam) that is worth it. Tests replace it.
var hostCameras = func(host CameraHost) []camInfo {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var hc CameraInfo
	var ok bool
	if host != nil {
		hc, ok, _ = host.Camera(ctx)
	} else {
		hc, ok = HostCamera(ctx)
	}
	if !ok || len(hc.Modes) == 0 {
		return nil
	}
	c := camInfo{id: hc.ID, name: hc.Name}
	for _, m := range hc.Modes {
		if len(m.Rates) > 0 {
			c.modes = append(c.modes, camMode{m.W, m.H, m.Rates, m.Portrait})
		}
	}
	if len(c.modes) == 0 {
		return nil
	}
	back, front := c, c
	back.facing, front.facing = "back", "front"
	return []camInfo{back, front}
}

// HostCamera is the camera that bacon gives: the system's default (macOS:
// the one chosen in Control Center), or the first that is not virtual;
// others, an iPhone's that gives pictures only when it is at hand among them,
// are left out.
func HostCamera(ctx context.Context) (CameraInfo, bool) {
	devs, err := hwcamera.Devices(ctx)
	if err != nil {
		return CameraInfo{}, false
	}
	var pick *hwcamera.DeviceInfo
	for i := range devs {
		d := &devs[i]
		if d.Virtual {
			continue
		}
		if pick == nil || d.Default && !pick.Default {
			pick = d
		}
	}
	if pick == nil {
		return CameraInfo{}, false
	}
	c := CameraInfo{ID: pick.ID, Name: pick.Name}
	seen, tall := map[[2]int]bool{}, map[[2]int]bool{}
	for _, m := range pick.Modes {
		if m.Height > m.Width {
			tall[[2]int{m.Width, m.Height}] = true
		}
	}
	for _, m := range pick.Modes {
		if m.Width < m.Height || m.Width*m.Height > camMaxPixels || m.Width%16 != 0 || seen[[2]int{m.Width, m.Height}] {
			continue
		}
		seen[[2]int{m.Width, m.Height}] = true
		rates := m.FrameRates
		if len(rates) == 0 {
			rates = []float64{30}
		}
		c.Modes = append(c.Modes, CameraMode{W: m.Width, H: m.Height, Rates: rates, Portrait: tall[[2]int{m.Height, m.Width}]})
	}
	sort.Slice(c.Modes, func(i, j int) bool { return c.Modes[i].W*c.Modes[i].H > c.Modes[j].W*c.Modes[j].H })
	return c, len(c.Modes) > 0
}

// camSource gives a camera's frames.
type camSource interface {
	Read(ctx context.Context) (*hwcamera.Frame, error)
	Close() error
}

// openHostCamera opens a host's camera for NV12 frames; tests replace it.
var openHostCamera = func(ctx context.Context, id string, w, h int, rate float64) (camSource, error) {
	return hwcamera.Open(ctx, id, hwcamera.WithSize(w, h), hwcamera.WithFrameRate(rate), hwcamera.WithFormat(hwcamera.NV12))
}

// setupCameras creates /dev/videoN for each of the host's cameras.
func (k *Kernel) setupCameras(dev, sys *vfs.Inode) {
	k.cams = hostCameras(k.CameraHost)
	if len(k.cams) == 0 {
		k.Unsupported("camera: the host has no camera")
		return
	}
	class := sys.Child("class").Child("video4linux")
	if class == nil {
		class = vfs.NewInode(sys.FS, S_IFDIR|0o555)
		sys.Child("class").SetChild("video4linux", class)
	}
	for i, c := range k.cams {
		name := "video" + itoa(i)
		n := vfs.NewInode(dev.FS, S_IFCHR|0o666)
		n.Rdev = vfs.Mkdev(videoMajor, uint32(i))
		n.GID = 44
		dev.SetChild(name, n)
		dir := vfs.NewInode(sys.FS, S_IFDIR|0o555)
		class.SetChild(name, dir)
		for f, text := range map[string]string{
			"name":   c.name + "\n",
			"dev":    itoa(videoMajor) + ":" + itoa(i) + "\n",
			"uevent": "MAJOR=" + itoa(videoMajor) + "\nMINOR=" + itoa(i) + "\nDEVNAME=" + name + "\n",
		} {
			dir.SetChild(f, genText(func() string { return text }))
		}
	}
}

// camFile is an open camera.
type camFile struct {
	fileBase
	k    *Kernel
	phys mm.Phys // guest memory, for the buffers
	cam  camInfo
	q    WaitQueue

	mu       sync.Mutex
	w, h     int
	rate     float64
	bufs     []*camBuf
	queued   []*camBuf
	filled   []*camBuf
	on       bool
	seq      uint32
	stop     context.CancelFunc
	done     chan struct{}
	closed   bool
	broken   bool // the host's camera failed: DQBUF is EIO, not a wait
	lastErr  string
	reported bool
}

type camBuf struct {
	index int
	off   uint64
	size  uint32
	mem   *mm.SharedObject
	state vidBufState
	used  uint32
	time  [16]byte
	seq   uint32
}

func (k *Kernel) openCamera(minor uint32) (FileOps, error) {
	if int(minor) >= len(k.cams) {
		return nil, ENXIO
	}
	c := k.cams[minor]
	m := c.modes[len(c.modes)-1] // the smallest, until S_FMT
	for _, x := range c.modes {
		if x.w == 1280 && x.h == 720 {
			m = x
		}
	}
	f := &camFile{k: k, phys: k.M.Mem, cam: c, w: m.w, h: m.h, rate: m.rates[0]}
	k.mu.Lock()
	if k.camFiles == nil {
		k.camFiles = map[*camFile]struct{}{}
	}
	k.camFiles[f] = struct{}{}
	k.mu.Unlock()
	return f, nil
}

// closeCameras stops every camera's capture, which writes guest memory. It
// runs before that goes away.
func (k *Kernel) closeCameras() {
	k.mu.Lock()
	var open []*camFile
	for f := range k.camFiles {
		open = append(open, f)
	}
	k.mu.Unlock()
	for _, f := range open {
		f.mu.Lock()
		f.closed = true
		f.mu.Unlock()
		f.streamOff()
	}
}

func (f *camFile) Release() {
	f.k.mu.Lock()
	delete(f.k.camFiles, f)
	f.k.mu.Unlock()
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	f.streamOff()
	f.mu.Lock()
	for _, b := range f.bufs {
		b.mem.Release()
	}
	f.bufs = nil
	f.mu.Unlock()
}

func (f *camFile) Queue() *WaitQueue { return &f.q }

func (f *camFile) Readiness(mask uint32) uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var r uint32
	if len(f.filled) > 0 {
		r |= POLLIN | POLLRDNORM
	}
	if f.broken {
		r |= POLLERR
	}
	return r & (mask | POLLERR)
}

func (f *camFile) Read(t *Thread, _ *File, p []byte) (int, error)  { return 0, EINVAL }
func (f *camFile) Write(t *Thread, _ *File, p []byte) (int, error) { return 0, EINVAL }

func (f *camFile) Mmap(off, length uint64) (*mm.SharedObject, uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, b := range f.bufs {
		if b.off == off && length <= (uint64(b.size)+mm.PageSize-1)&^(mm.PageSize-1) {
			return b.mem, 0, nil
		}
	}
	return nil, 0, EINVAL
}

// camArgSize is the size of the argument of each ioctl that a camera takes.
var camArgSize = map[uint64]int{
	0: 104, 2: 64, 4: 208, 5: 208, 8: 20, 9: 88, 15: 88, 17: 88, 18: 4, 19: 4, 21: 204, 22: 204,
	26: 80, 27: 8, 28: 8, 36: 68, 38: 4, 39: 4, 64: 208, 74: 44, 75: 52, 103: 232,
}

func (f *camFile) Ioctl(t *Thread, file *File, cmd, arg uint64) (uint64, error) {
	nr := cmd & 0xff
	size := camArgSize[nr]
	if cmd>>8&0xff != 'V' || size == 0 || int(cmd>>16&0x3fff) != size {
		return 0, ENOTTY
	}
	m := t.P.MM
	b := make([]byte, size)
	if cmd>>30&1 != 0 {
		if err := m.CopyIn(arg, b); err != nil {
			return 0, EFAULT
		}
	}
	var err error
	if nr == 17 {
		err = f.dequeue(t, file, b)
	} else {
		err = f.ioctl(nr, b)
	}
	if err != nil {
		return 0, err
	}
	if cmd>>31&1 != 0 {
		return 0, m.CopyOut(arg, b)
	}
	return 0, nil
}

func (f *camFile) ioctl(nr uint64, b []byte) error {
	le := binary.LittleEndian
	switch nr {
	case 18: // STREAMON
		if le.Uint32(b) != camTypeVideo {
			return EINVAL
		}
		return f.streamOn()
	case 19: // STREAMOFF
		if le.Uint32(b) != camTypeVideo {
			return EINVAL
		}
		f.streamOff()
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return ENODEV
	}
	switch nr {
	case 0: // QUERYCAP
		const caps = 0x1 | 0x4000000 | 0x200000 // VIDEO_CAPTURE, STREAMING, EXT_PIX_FORMAT
		copy(b[0:15], "uvcvideo")
		copy(b[16:47], f.cam.name)
		copy(b[48:79], "bacon:"+f.cam.facing) // bacon's camera HAL reads the facing from it
		le.PutUint32(b[80:], 6<<16|1<<8)
		le.PutUint32(b[84:], caps|0x80000000) // DEVICE_CAPS
		le.PutUint32(b[88:], caps)
	case 2: // ENUM_FMT
		if le.Uint32(b[4:]) != camTypeVideo || le.Uint32(b) != 0 {
			return EINVAL
		}
		le.PutUint32(b[8:], 1) // COMPRESSED
		clear(b[12:44])
		copy(b[12:43], "Motion-JPEG")
		le.PutUint32(b[44:], camFourccMJPG)
	case 4: // G_FMT
		if le.Uint32(b) != camTypeVideo {
			return EINVAL
		}
		f.putFormat(b)
	case 5, 64: // S_FMT, TRY_FMT
		if le.Uint32(b) != camTypeVideo {
			return EINVAL
		}
		m := f.closest(int(le.Uint32(b[8:])), int(le.Uint32(b[12:])))
		if nr == 5 {
			if f.on || len(f.bufs) > 0 && (m.w != f.w || m.h != f.h) {
				return EBUSY
			}
			f.w, f.h = m.w, m.h
			if !hasRate(m, f.rate) {
				f.rate = m.rates[0]
			}
			f.putFormat(b)
		} else {
			w, h := f.w, f.h
			f.w, f.h = m.w, m.h
			f.putFormat(b)
			f.w, f.h = w, h
		}
	case 8: // REQBUFS
		if le.Uint32(b[4:]) != camTypeVideo || le.Uint32(b[8:]) != memoryMmap {
			return EINVAL
		}
		if f.on {
			return EBUSY
		}
		for _, x := range f.bufs {
			x.mem.Release()
		}
		f.bufs, f.queued, f.filled = nil, nil, nil
		count := min(int(le.Uint32(b)), 32)
		size := f.bufSize()
		step := (uint64(size) + mm.PageSize - 1) &^ (mm.PageSize - 1)
		for i := range count {
			f.bufs = append(f.bufs, &camBuf{index: i, off: uint64(i) * step, size: size, mem: mm.NewSharedObject(f.phys, nil)})
		}
		le.PutUint32(b, uint32(count))
		le.PutUint32(b[12:], 1) // CAP_SUPPORTS_MMAP
	case 9, 15: // QUERYBUF, QBUF
		if le.Uint32(b[4:]) != camTypeVideo {
			return EINVAL
		}
		i := le.Uint32(b)
		if i >= uint32(len(f.bufs)) {
			return EINVAL
		}
		buf := f.bufs[i]
		if nr == 15 {
			if le.Uint32(b[60:]) != memoryMmap || buf.state != bufIdle {
				return EINVAL
			}
			buf.state = bufInUse
			f.queued = append(f.queued, buf)
		}
		f.putBuffer(b, buf)
	case 21, 22: // G_PARM, S_PARM
		if le.Uint32(b) != camTypeVideo {
			return EINVAL
		}
		if nr == 22 {
			if num, den := le.Uint32(b[12:]), le.Uint32(b[16:]); num > 0 && den > 0 {
				f.rate = f.closestRate(float64(den) / float64(num))
			}
		}
		clear(b[4:])
		le.PutUint32(b[4:], 0x1000) // TIMEPERFRAME
		num, den := rateFraction(f.rate)
		le.PutUint32(b[12:], num)
		le.PutUint32(b[16:], den)
		le.PutUint32(b[24:], 0)
	case 26: // ENUMINPUT
		if le.Uint32(b) != 0 {
			return EINVAL
		}
		clear(b[4:])
		copy(b[4:35], "Camera 1")
		le.PutUint32(b[36:], 2) // CAMERA
	case 38: // G_INPUT
		le.PutUint32(b, 0)
	case 39: // S_INPUT
		if le.Uint32(b) != 0 {
			return EINVAL
		}
	case 74: // ENUM_FRAMESIZES
		i := int(le.Uint32(b))
		if le.Uint32(b[4:]) != camFourccMJPG || i >= len(f.cam.modes) {
			return EINVAL
		}
		le.PutUint32(b[8:], 1) // DISCRETE
		le.PutUint32(b[12:], uint32(f.cam.modes[i].w))
		le.PutUint32(b[16:], uint32(f.cam.modes[i].h))
	case 75: // ENUM_FRAMEINTERVALS
		i := int(le.Uint32(b))
		if le.Uint32(b[4:]) != camFourccMJPG {
			return EINVAL
		}
		m, ok := f.mode(int(le.Uint32(b[8:])), int(le.Uint32(b[12:])))
		if !ok || i >= len(m.rates) {
			return EINVAL
		}
		le.PutUint32(b[16:], 1) // DISCRETE
		num, den := rateFraction(m.rates[i])
		le.PutUint32(b[20:], num)
		le.PutUint32(b[24:], den)
	default: // controls: none
		return EINVAL
	}
	return nil
}

func (f *camFile) putFormat(b []byte) {
	le := binary.LittleEndian
	clear(b[8:])
	le.PutUint32(b[8:], uint32(f.w))
	le.PutUint32(b[12:], uint32(f.h))
	le.PutUint32(b[16:], camFourccMJPG)
	le.PutUint32(b[20:], 1) // FIELD_NONE
	le.PutUint32(b[28:], f.bufSize())
	le.PutUint32(b[32:], 7) // COLORSPACE_JPEG
}

// bufSize is the room for a frame's JPEG, as a USB camera's: two bytes a
// pixel, which Android's external camera HAL takes as the most.
func (f *camFile) bufSize() uint32 { return uint32(f.w * f.h * 2) }

func (f *camFile) putBuffer(b []byte, buf *camBuf) {
	le := binary.LittleEndian
	flags := uint32(0x1 | 0x2000) // MAPPED, TIMESTAMP_MONOTONIC
	switch buf.state {
	case bufInUse:
		flags |= 0x2 // QUEUED
	case bufFilled:
		flags |= 0x4 // DONE
	}
	le.PutUint32(b, uint32(buf.index))
	le.PutUint32(b[4:], camTypeVideo)
	le.PutUint32(b[8:], buf.used)
	le.PutUint32(b[12:], flags)
	le.PutUint32(b[16:], 1)
	copy(b[24:40], buf.time[:])
	le.PutUint32(b[56:], buf.seq)
	le.PutUint32(b[60:], memoryMmap)
	le.PutUint64(b[64:], buf.off)
	le.PutUint32(b[72:], buf.size)
}

func (f *camFile) mode(w, h int) (camMode, bool) {
	for _, m := range f.cam.modes {
		if m.w == w && m.h == h {
			return m, true
		}
	}
	return camMode{}, false
}

// closest is the mode nearest to w x h.
func (f *camFile) closest(w, h int) camMode {
	best, d := f.cam.modes[0], -1
	for _, m := range f.cam.modes {
		x := abs(m.w-w) + abs(m.h-h)
		if d < 0 || x < d {
			best, d = m, x
		}
	}
	return best
}

func (f *camFile) closestRate(r float64) float64 {
	m, _ := f.mode(f.w, f.h)
	best := m.rates[0]
	for _, x := range m.rates {
		if abs64(x-r) < abs64(best-r) {
			best = x
		}
	}
	return best
}

func hasRate(m camMode, r float64) bool {
	for _, x := range m.rates {
		if x == r {
			return true
		}
	}
	return false
}

// rateFraction is the time per frame of a rate, as V4L2 has it.
func rateFraction(r float64) (num, den uint32) {
	if r == float64(int(r)) {
		return 1, uint32(r)
	}
	return 1000, uint32(r*1000 + 0.5)
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func abs64(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

// dequeue is DQBUF, which waits for a frame unless the file is non-blocking.
func (f *camFile) dequeue(t *Thread, file *File, b []byte) error {
	le := binary.LittleEndian
	if le.Uint32(b[4:]) != camTypeVideo || le.Uint32(b[60:]) != memoryMmap {
		return EINVAL
	}
	var ch chan struct{}
	if !file.NonBlock() {
		ch = make(chan struct{}, 1)
		f.q.Subscribe(ch)
		defer f.q.Unsubscribe(ch)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for len(f.filled) == 0 {
		if f.broken {
			return EIO
		}
		if !f.on || ch == nil {
			if f.closed {
				return ENODEV
			}
			return EAGAIN
		}
		f.mu.Unlock()
		err := t.Block(ch, -1)
		f.mu.Lock()
		if err == EINTR {
			return ERESTARTSYS
		}
	}
	buf := f.filled[0]
	f.filled = f.filled[1:]
	buf.state = bufIdle
	f.putBuffer(b, buf)
	return nil
}

func (f *camFile) streamOn() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return ENODEV
	}
	if f.on {
		return nil
	}
	if len(f.bufs) == 0 {
		return EINVAL
	}
	ctx, cancel := context.WithCancel(context.Background())
	f.on, f.stop, f.done = true, cancel, make(chan struct{})
	go f.capture(ctx, f.w, f.h, f.rate, f.done)
	return nil
}

// fail makes the waits for frames end: the host's camera gives none.
func (f *camFile) fail() {
	f.mu.Lock()
	f.broken = true
	f.mu.Unlock()
	f.q.Notify()
}

func (f *camFile) streamOff() {
	f.mu.Lock()
	stop, done := f.stop, f.done
	f.on, f.stop, f.done, f.broken = false, nil, nil, false
	for _, b := range f.bufs {
		b.state, b.used = bufIdle, 0
	}
	f.queued, f.filled = nil, nil
	f.mu.Unlock()
	if stop != nil {
		stop()
		<-done
	}
	f.q.Notify()
}

// capture reads the host's camera while the stream is on, and puts each
// frame, as JPEG, into the next queued buffer; frames with none are dropped,
// as a USB camera's are.
func (f *camFile) capture(ctx context.Context, w, h int, rate float64, done chan struct{}) {
	defer close(done)
	// A camera that opens and gives nothing (an iPhone's, out of reach)
	// would leave the HAL in DQBUF for ever.
	var got atomic.Bool
	first := time.AfterFunc(camFirstFrame, func() {
		if !got.Load() && ctx.Err() == nil {
			f.report("camera: " + f.cam.name + ": no frame in " + camFirstFrame.String())
			f.fail()
		}
	})
	defer first.Stop()
	failed := func(err error) {
		if ctx.Err() == nil {
			f.report("camera: " + f.cam.name + ": " + err.Error())
			f.fail()
		}
	}
	var out bytes.Buffer
	if host := f.k.CameraHost; host != nil {
		cam, err := host.Open(ctx, f.cam.id, w, h, rate)
		if err != nil {
			failed(err)
			<-ctx.Done()
			return
		}
		defer cam.Close()
		for {
			out.Reset()
			if err := cam.Next(ctx, &out); err != nil {
				failed(err)
				return
			}
			got.Store(true)
			f.deliver(out.Bytes())
		}
	}
	// A portrait picture where apps show the frames turned (the device
	// upright): the camera's portrait mode where it has one (a Mac's:
	// 1080x1920), else the middle of its landscape one; the landscape mode
	// as it is where they show them as they are (the device on its side).
	// (Frames that bacon serve sends, above, are not turned.)
	ow, oh := w, h
	if m, ok := f.mode(w, h); ok && m.portrait && camTurn(f.cam.facing == "front", f.rotation())&1 != 0 {
		ow, oh = h, w
	}
	cam, err := openHostCamera(ctx, f.cam.id, ow, oh, rate)
	if err != nil {
		failed(err)
		<-ctx.Done()
		return
	}
	defer cam.Close()
	img := &image.YCbCr{SubsampleRatio: image.YCbCrSubsampleRatio420}
	for {
		fr, err := cam.Read(ctx)
		if err != nil {
			failed(err)
			return
		}
		got.Store(true)
		f.mu.Lock()
		want := len(f.queued) > 0
		f.mu.Unlock()
		if !want {
			fr.Release()
			continue
		}
		out.Reset()
		toDisplay(img, fr, w, h, camTurn(f.cam.facing == "front", f.rotation()))
		fr.Release()
		err = jpeg.Encode(&out, img, &jpeg.Options{Quality: camQuality})
		if err != nil {
			continue
		}
		f.deliver(out.Bytes())
	}
}

// CameraJPEG encodes an NV12 frame as JPEG into out, through img, which it
// keeps for the next frame.
func CameraJPEG(out *bytes.Buffer, img *image.YCbCr, fr *hwcamera.Frame) error {
	toYCbCr(img, fr)
	return jpeg.Encode(out, img, &jpeg.Options{Quality: camQuality})
}

// deliver puts a frame, JPEG, into the next queued buffer; without one, or
// with one too small, the frame is dropped, as a USB camera's are.
func (f *camFile) deliver(frame []byte) {
	now := monotonicNow()
	f.mu.Lock()
	if !f.on || len(f.queued) == 0 {
		f.mu.Unlock()
		return
	}
	buf := f.queued[0]
	if len(frame) > int(buf.size) || buf.mem.WriteAt(frame, 0) != nil {
		f.mu.Unlock()
		return // the frame is dropped; the buffer waits for the next
	}
	f.queued = f.queued[1:]
	buf.used = uint32(len(frame))
	le := binary.LittleEndian
	le.PutUint64(buf.time[:], uint64(now/time.Second))
	le.PutUint64(buf.time[8:], uint64(now%time.Second/time.Microsecond))
	buf.seq = f.seq
	f.seq++
	buf.state = bufFilled
	f.filled = append(f.filled, buf)
	f.mu.Unlock()
	f.q.Notify()
}

// toYCbCr points img at frame's NV12 planes, the chroma split in two.
func toYCbCr(img *image.YCbCr, fr *hwcamera.Frame) {
	w, h := fr.Width, fr.Height
	cw, ch := (w+1)/2, (h+1)/2
	if img.Rect.Dx() != w || img.Rect.Dy() != h {
		*img = image.YCbCr{
			Y: make([]byte, w*h), Cb: make([]byte, cw*ch), Cr: make([]byte, cw*ch),
			YStride: w, CStride: cw, SubsampleRatio: image.YCbCrSubsampleRatio420, Rect: image.Rect(0, 0, w, h),
		}
	}
	ys, uvs := fr.Strides[0], fr.Strides[1]
	for y := range h {
		copy(img.Y[y*w:y*w+w], fr.Planes[0][y*ys:])
	}
	for y := range ch {
		row := fr.Planes[1][y*uvs:]
		cb, cr := img.Cb[y*cw:y*cw+cw], img.Cr[y*cw:y*cw+cw]
		for x := range cw {
			cb[x], cr[x] = row[2*x], row[2*x+1]
		}
	}
}

// camTurn is how many quarter turns clockwise apps turn the frames of a
// camera for the screen, with the device turned rot quarter turns
// counterclockwise (Android's Surface.ROTATION_*): the sensor's orientation
// (a back camera's 90 degrees, a front one's 270: bacon's camera HAL says
// so) less the device's for a back camera, and plus it for a front one.
func camTurn(front bool, rot int) int {
	if front {
		return (3 + rot) & 3
	}
	return (1 - rot) & 3
}

// toDisplay puts into img, of w by h (the mode, landscape), the picture of
// frame that apps show upright when they turn it turn quarter turns
// clockwise: what a phone's camera gives, whose sensor turns with the
// device, of a webcam that does not. The display is h by w for an odd turn
// (portrait) and w by h for an even one; it shows the part of the frame of
// its shape, the whole frame where the shapes are the same (nearest
// pixels).
func toDisplay(img *image.YCbCr, fr *hwcamera.Frame, w, h, turn int) {
	cw, ch := (w+1)/2, (h+1)/2
	if img.Rect.Dx() != w || img.Rect.Dy() != h {
		*img = image.YCbCr{
			Y: make([]byte, w*h), Cb: make([]byte, cw*ch), Cr: make([]byte, cw*ch),
			YStride: w, CStride: cw, SubsampleRatio: image.YCbCrSubsampleRatio420, Rect: image.Rect(0, 0, w, h),
		}
	}
	dw, dh := w, h
	if turn&1 != 0 {
		dw, dh = h, w
	}
	fw, fh := fr.Width, fr.Height
	cropW, cropH := min(fw, fh*dw/dh), min(fh, fw*dh/dw)
	offX, offY := (fw-cropW)/2, (fh-cropH)/2
	// The display's point of the buffer's (bx, by), the buffer turned turn
	// quarter turns clockwise.
	src := func(bx, by int) (int, int) {
		var dx, dy int
		switch turn & 3 {
		case 0:
			dx, dy = bx, by
		case 1:
			dx, dy = h-1-by, bx
		case 2:
			dx, dy = w-1-bx, h-1-by
		case 3:
			dx, dy = by, w-1-bx
		}
		return offX + dx*cropW/dw, offY + dy*cropH/dh
	}
	ys, uvs := fr.Strides[0], fr.Strides[1]
	yp, uvp := fr.Planes[0], fr.Planes[1]
	for by := range h {
		row := img.Y[by*w : by*w+w]
		for bx := range w {
			sx, sy := src(bx, by)
			row[bx] = yp[sy*ys+sx]
		}
	}
	for by := range ch {
		cb, cr := img.Cb[by*cw:by*cw+cw], img.Cr[by*cw:by*cw+cw]
		for bx := range cw {
			sx, sy := src(min(2*bx, w-1), min(2*by, h-1))
			at := sy/2*uvs + sx/2*2
			cb[bx], cr[bx] = uvp[at], uvp[at+1]
		}
	}
}

// rotation is how the device is turned now (the viewer's, as bacon
// android rotate sets it).
func (f *camFile) rotation() int {
	if f.k == nil || f.k.Screen == nil {
		return 0
	}
	return f.k.Screen.Rotation()
}

func (f *camFile) report(msg string) {
	f.mu.Lock()
	seen := msg == f.lastErr
	f.lastErr = msg
	f.mu.Unlock()
	if !seen && f.k != nil {
		f.k.Unsupported(msg)
	}
}
