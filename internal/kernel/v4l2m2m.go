package kernel

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/shibukawa/hwmediacodec"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/video"
)

// This file is the engine of the V4L2 codec devices (v4l2.go): two queues of
// buffers and a goroutine that passes the contents of one through a hardware
// codec of the host into the other. The behaviour follows "Memory-to-Memory
// Stateful Video Decoder Interface" (and Encoder) of the kernel documentation.
//
// The OUTPUT queue is what the application outputs to the device; the
// CAPTURE queue is what it captures from it.

var fourNV12 = binary.LittleEndian.Uint32([]byte("NV12"))
var fourYU12 = binary.LittleEndian.Uint32([]byte("YU12"))

// Buffer flags (V4L2_BUF_FLAG_*).
const (
	bufMapped   = 0x1
	bufQueued   = 0x2
	bufDone     = 0x4
	bufKeyframe = 0x8
	bufPFrame   = 0x10
	bufError    = 0x40
	bufCopyTime = 0x4000
	bufLast     = 0x100000
)

// Events (V4L2_EVENT_*).
const (
	eventEOS          = 2
	eventSourceChange = 5
)

type vidBufState int

const (
	bufIdle   vidBufState = iota // with the application
	bufInUse                     // queued or being processed
	bufFilled                    // waiting to be dequeued
)

type vidBuf struct {
	index int
	off   uint64 // mmap offset
	size  uint32
	mem   *mm.SharedObject

	state    vidBufState
	used     uint32
	flags    uint32
	time     [16]byte // struct timeval, copied from input to output
	seq      uint32
	forceKey bool
}

type vidFormat struct {
	fourcc uint32
	w, h   int
	size   uint32
	color  [5]uint32 // colorspace, flags, ycbcr encoding, quantization, transfer function
}

func (f *vidFormat) raw() bool { return f.fourcc == fourNV12 || f.fourcc == fourYU12 }

// fix brings the format within the device's limits.
func (f *vidFormat) fix() {
	f.w = min(max(f.w+f.w&1, 16), 8192)
	f.h = min(max(f.h+f.h&1, 16), 8192)
	raw := uint32(f.w * f.h * 3 / 2)
	if f.raw() {
		f.size = raw
	} else {
		// Memory is only used for what gets written, so be generous.
		f.size = min(max(f.size, raw, 1<<20), 32<<20)
	}
}

type vidQueue struct {
	capture bool
	fmt     vidFormat
	w, h    int // visible size
	bufs    []*vidBuf
	allocW  int // format when bufs were allocated
	allocH  int
	queued  []*vidBuf
	filled  []*vidBuf
	on      bool
	seq     uint32
}

func (q *vidQueue) setSize(w, h int) {
	q.fmt.w, q.fmt.h = w, h
	q.fmt.fix()
	q.w, q.h = min(w, q.fmt.w), min(h, q.fmt.h)
}

// busy reports whether the device holds any buffer.
func (q *vidQueue) busy() bool {
	for _, b := range q.bufs {
		if b.state != bufIdle {
			return true
		}
	}
	return false
}

// reset takes all buffers away from the device.
func (q *vidQueue) reset() {
	for _, b := range q.bufs {
		b.state = bufIdle
	}
	q.queued, q.filled, q.seq = nil, nil, 0
}

func (q *vidQueue) free() {
	q.reset()
	for _, b := range q.bufs {
		b.mem.Release()
	}
	q.bufs = nil
}

func (q *vidQueue) finish(b *vidBuf, flags uint32) {
	b.state = bufFilled
	b.flags = flags
	b.seq = q.seq
	q.seq++
	q.filled = append(q.filled, b)
}

// vidEncoding holds the encoder controls.
type vidEncoding struct {
	bitrate int
	gop     int
	cbr     bool
	profile hwmediacodec.Profile
	fps     [2]uint32 // numerator, denominator
}

// vidM2M is an open codec device.
type vidM2M struct {
	enc  bool
	phys mm.Phys
	logf func(string, ...any)
	wake func() // tells pollers that something changed

	mu       sync.Mutex
	cond     *sync.Cond // signals the worker
	out, cap vidQueue
	encoding vidEncoding
	controls map[uint32]int32
	forceKey bool // for the next picture
	events   []uint32
	subs     map[uint32]bool
	source   [2]int // decoder: picture size of the stream, once known
	next     [2]int // the size after the buffer marked LAST, if it changes there
	evSeq    uint32
	running  bool // the worker was started
	closed   bool
	broken   bool // the codec failed for good
	epoch    int  // counts discarded streams
	draining bool // a STOP command is in progress
	halted   bool // drained: waits for START
	lastRead bool // the application has the buffer marked LAST
}

func newVidM2M(enc bool, phys mm.Phys, logf func(string, ...any), wake func()) *vidM2M {
	v := &vidM2M{enc: enc, phys: phys, logf: logf, wake: wake, subs: map[uint32]bool{}}
	v.cond = sync.NewCond(&v.mu)
	v.cap.capture = true
	coded := uint32(0)
	if c := video.Hardware(v.direction()); len(c) > 0 {
		coded = video.FourCC(c[0])
	}
	v.out.fmt = vidFormat{fourcc: coded, w: 640, h: 480}
	v.cap.fmt = vidFormat{fourcc: fourNV12, w: 640, h: 480}
	if enc {
		v.out.fmt.fourcc, v.cap.fmt.fourcc = fourNV12, coded
	}
	for _, q := range []*vidQueue{&v.out, &v.cap} {
		q.fmt.fix()
		q.w, q.h = q.fmt.w, q.fmt.h
	}
	v.encoding = vidEncoding{gop: 60, fps: [2]uint32{30, 1}}
	return v
}

func (v *vidM2M) direction() hwmediacodec.Direction {
	if v.enc {
		return hwmediacodec.Encode
	}
	return hwmediacodec.Decode
}

// formats lists the pixel formats of a queue.
func (v *vidM2M) formats(capture bool) []uint32 {
	codecs := video.Hardware(v.direction())
	if len(codecs) == 0 {
		return nil
	}
	if capture != v.enc {
		return []uint32{fourNV12, fourYU12}
	}
	var out []uint32
	for _, c := range codecs {
		out = append(out, video.FourCC(c))
	}
	return out
}

func (v *vidM2M) codec() hwmediacodec.Codec {
	f := v.out.fmt.fourcc
	if v.enc {
		f = v.cap.fmt.fourcc
	}
	if f == video.FourCC(hwmediacodec.HEVC) {
		return hwmediacodec.HEVC
	}
	return hwmediacodec.H264
}

// changed wakes everybody up. Called with mu held.
func (v *vidM2M) changed() {
	v.cond.Broadcast()
	v.wake()
}

func (v *vidM2M) event(typ uint32) {
	if v.subs[typ] {
		v.events = append(v.events, typ)
	}
}

// encCaptureBuffers is the fewest buffers the encoder's CAPTURE queue gets.
const encCaptureBuffers = 16

// allocate is REQBUFS.
func (v *vidM2M) allocate(q *vidQueue, count int) (int, error) {
	if q.on {
		return 0, EBUSY
	}
	q.free()
	count = min(count, 32)
	if v.enc && q.capture && count > 0 {
		// ffmpeg asks for 4 and passes each one on to its muxer thread
		// before it queues it again. When all of them are out at the
		// end of the stream, it takes the stream as drained and loses
		// what the encoder still holds (VideoToolbox: the last frame or
		// two). Drivers may give more than asked; the pages are only
		// allocated when written.
		count = max(count, encCaptureBuffers)
	}
	base := uint64(0)
	if q.capture {
		base = 1 << 30
	}
	step := (uint64(q.fmt.size) + mm.PageSize - 1) &^ (mm.PageSize - 1)
	for i := 0; i < count; i++ {
		q.bufs = append(q.bufs, &vidBuf{
			index: i, off: base + uint64(i)*step, size: q.fmt.size, mem: mm.NewSharedObject(v.phys, nil),
		})
	}
	q.allocW, q.allocH = q.fmt.w, q.fmt.h
	v.changed()
	return count, nil
}

// enqueue is QBUF.
func (v *vidM2M) enqueue(q *vidQueue, b *vidBuf) {
	b.state = bufInUse
	q.queued = append(q.queued, b)
	// Find out the picture size at once, so that applications that set up
	// the CAPTURE queue right after the first packet get the right one.
	if !v.enc && !q.capture && len(v.cap.bufs) == 0 {
		head := make([]byte, min(b.used, 4096))
		b.mem.ReadAt(head, 0)
		if w, h, ok := video.StreamSize(v.codec(), head); ok {
			v.sourceSize(w, h)
		}
	}
	v.changed()
}

// sourceSize makes the stream's picture size the CAPTURE format.
func (v *vidM2M) sourceSize(w, h int) {
	if v.source == [2]int{w, h} && v.cap.w == w && v.cap.h == h {
		return
	}
	v.source = [2]int{w, h}
	v.cap.setSize(w, h)
	v.event(eventSourceChange)
	v.changed()
}

func (v *vidM2M) dequeue(q *vidQueue) (*vidBuf, error) {
	switch {
	case v.broken:
		return nil, EIO
	case len(q.filled) > 0:
		b := q.filled[0]
		q.filled = q.filled[1:]
		b.state = bufIdle
		if q.capture && b.flags&bufLast != 0 {
			v.lastRead = true
			if v.next != [2]int{} {
				// The event has to be there before anybody sees EPIPE, which
				// would look like the end of the stream.
				v.sourceSize(v.next[0], v.next[1])
				v.next = [2]int{}
			}
		}
		v.changed() // a size change may wait for this
		return b, nil
	case !q.on:
		return nil, EINVAL
	case q.capture && v.lastRead:
		return nil, EPIPE
	}
	return nil, EAGAIN
}

func (v *vidM2M) streamOn(q *vidQueue) error {
	if len(q.bufs) == 0 {
		return EINVAL
	}
	if !q.on {
		q.on = true
		if v.halted {
			v.resume()
		}
	}
	if !v.running {
		v.running = true
		go v.run()
	}
	v.changed()
	return nil
}

func (v *vidM2M) streamOff(q *vidQueue) {
	q.on = false
	q.reset()
	if q.capture {
		v.lastRead = false
	} else {
		v.epoch++ // what is still in the codec is dropped
		v.draining, v.halted = false, false
		v.next = [2]int{}
	}
	v.changed()
}

func (v *vidM2M) resume() {
	v.halted, v.lastRead = false, false
	v.changed()
}

// stop is the STOP command: finish what is queued, then halt.
func (v *vidM2M) stop() {
	if v.out.on && !v.halted {
		v.draining = true
		v.changed()
	}
}

func (v *vidM2M) ready() uint32 {
	r := uint32(0)
	if len(v.events) > 0 {
		r |= POLLPRI
	}
	if v.broken {
		return r | POLLIN | POLLRDNORM | POLLOUT | POLLWRNORM // DQBUF reports it
	}
	if (!v.out.on || !v.out.busy()) && (!v.cap.on || !v.cap.busy() && !v.lastRead) {
		return r | POLLERR
	}
	if len(v.out.filled) > 0 {
		r |= POLLOUT | POLLWRNORM
	}
	if len(v.cap.filled) > 0 || v.cap.on && v.lastRead {
		r |= POLLIN | POLLRDNORM
	}
	return r
}

// close ends the device. The worker closes the codec on its own time, but
// does not touch guest memory any more.
func (v *vidM2M) close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed = true
	v.epoch++
	v.out.on, v.cap.on = false, false
	v.out.free()
	v.cap.free()
	v.changed()
}

// vidSession is the codec's side of one stream. Only the worker uses it.
type vidSession struct {
	v      *vidM2M
	epoch  int
	codec  hwmediacodec.Codec
	dec    hwmediacodec.Decoder
	enc    hwmediacodec.Encoder
	w, h   int // decoder: picture size in the stream
	count  int64
	pts    int64 // encoder: last timestamp
	times  map[int64][16]byte
	frames int
	errors int
	sent   time.Time // when the codec last took input
	ending bool      // flushing for a STOP command
	frame  []byte    // scratch
	scrap  []byte
}

func (s *vidSession) close() {
	if s.dec != nil {
		s.dec.Close()
	}
	if s.enc != nil {
		s.enc.Close()
	}
	s.dec, s.enc = nil, nil
}

var vidCtx = context.Background()

func (v *vidM2M) run() {
	v.mu.Lock()
	defer v.mu.Unlock()
	s := &vidSession{v: v, epoch: -1}
	unlocked := func(f func()) {
		v.mu.Unlock()
		defer v.mu.Lock()
		f()
	}
	for {
		switch {
		case v.closed:
			unlocked(s.close)
			return
		case s.epoch != v.epoch:
			unlocked(s.close)
			s = &vidSession{v: v, epoch: v.epoch, codec: v.codec(), times: map[int64][16]byte{}}
		case v.broken || v.halted || !v.out.on:
			v.cond.Wait()
		case len(v.out.queued) > 0:
			b := v.out.queued[0]
			v.out.queued = v.out.queued[1:]
			data := make([]byte, b.used)
			b.mem.ReadAt(data, 0)
			settings, size, raw := v.encoding, [2]int{v.out.w, v.out.h}, v.out.fmt
			time, key := b.time, b.forceKey
			var err error
			unlocked(func() {
				if v.enc {
					err = s.encode(data, raw, size, settings, time, key)
				} else if len(data) > 0 {
					err = s.decode(data, time)
				}
			})
			if s.epoch != v.epoch {
				continue // b was taken back
			}
			flags := uint32(0)
			if err != nil {
				flags = bufError
				v.logf("video: %v", err)
				s.errors++
				if v.enc || errors.Is(err, hwmediacodec.ErrUnsupported) || s.frames == 0 && s.errors >= 10 {
					v.broken = true
				}
			}
			v.out.finish(b, flags)
			v.changed()
		case v.draining:
			var err error
			unlocked(func() { err = s.flush(true); s.close() })
			if s.epoch != v.epoch {
				continue
			}
			if err != nil {
				v.logf("video: %v", err)
				v.broken, v.draining = true, false
				v.changed()
			}
		case s.lingering():
			var err error
			unlocked(func() { err = s.collect() })
			if s.epoch == v.epoch && err != nil {
				v.logf("video: %v", err)
				v.broken = true
				v.changed()
			}
		default:
			v.cond.Wait()
		}
	}
}

// vidLinger is how long the worker keeps looking for results after the last
// input. VideoToolbox delivers them from a thread of its own, so a result may
// come after Send has returned; an application that holds back its input
// until it has the result for an earlier frame (GStreamer's encoder, with
// two OUTPUT buffers) would wait for it forever.
const vidLinger = 100 * time.Millisecond

// vidNow is time.Now, for functions whose arguments hide the package.
var vidNow = time.Now

// lingering reports whether results may still come without more input.
func (s *vidSession) lingering() bool {
	if time.Since(s.sent) >= vidLinger {
		return false
	}
	if s.enc != nil {
		return s.frames < int(s.count) // one packet for each frame
	}
	return s.dec != nil
}

// collect delivers the results that are ready, or waits a moment if there
// are none.
func (s *vidSession) collect() error {
	for got := false; ; got = true {
		var err error
		if s.enc != nil {
			var p hwmediacodec.Packet
			if p, err = s.enc.Receive(vidCtx); err == nil && !s.emit(p, 0) {
				return nil
			}
		} else {
			var f *hwmediacodec.Frame
			if f, err = s.dec.Receive(vidCtx); err == nil && !s.show(f, 0) {
				return nil
			}
		}
		if errors.Is(err, hwmediacodec.ErrAgain) {
			if !got {
				time.Sleep(time.Millisecond)
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// deliver hands a result to the application: it waits for a CAPTURE buffer
// and fills it. Without data, only the flags count. It reports false if the
// stream was discarded meanwhile.
func (s *vidSession) deliver(data []byte, w, h int, time [16]byte, flags uint32) bool {
	v := s.v
	v.mu.Lock()
	defer v.mu.Unlock()
	q := &v.cap
	for {
		sized := v.enc || data == nil
		if s.epoch != v.epoch {
			return false
		}
		if !sized && (q.w != w || q.h != h) && len(q.filled) == 0 {
			v.sourceSize(w, h)
		}
		if !sized {
			want := vidFormat{fourcc: fourNV12, w: w, h: h}
			want.fix()
			sized = q.w == w && q.h == h && q.allocW == want.w && q.allocH == want.h
		}
		if q.on && sized && len(q.queued) > 0 {
			break
		}
		v.cond.Wait()
	}
	b := q.queued[0]
	q.queued = q.queued[1:]
	if !v.enc && q.fmt.fourcc == fourYU12 && data != nil {
		s.scrap = append(s.scrap[:0], data...)
		video.NV12ToI420(s.scrap, data, q.fmt.w, q.fmt.h)
		data = s.scrap
	}
	if len(data) > int(b.size) {
		data, flags = data[:b.size], flags|bufError
	}
	if err := b.mem.WriteAt(data, 0); err != nil {
		flags |= bufError
		v.logf("video: %v", err)
	}
	b.used, b.time = uint32(len(data)), time
	q.finish(b, flags)
	if data != nil {
		s.frames++
	}
	if s.ending && flags&bufLast != 0 {
		// Together with the buffer: the application may go on at once.
		v.draining, v.halted = false, true
		v.event(eventEOS)
	}
	v.changed()
	return true
}

func (s *vidSession) takeTime(pts int64) [16]byte {
	t := s.times[pts]
	delete(s.times, pts)
	return t
}

// ---- decoding ----

// ptsStep is the spacing of the timestamps given to the decoder. They only
// serve to find the application's timestamp for a frame again.
const ptsStep = 3000

func (s *vidSession) decode(data []byte, time [16]byte) error {
	if w, h, ok := video.StreamSize(s.codec, data); ok && (w != s.w || h != s.h) {
		if s.dec != nil {
			// The decoder is opened anew for another size; first comes
			// what is left of the old one.
			s.v.mu.Lock()
			if s.epoch == s.v.epoch {
				s.v.next = [2]int{w, h}
			}
			s.v.mu.Unlock()
			if err := s.flush(false); err != nil {
				return err
			}
			s.close()
		}
		s.w, s.h = w, h
	}
	if s.dec == nil {
		d, err := hwmediacodec.NewDecoder(vidCtx, s.codec)
		if err != nil {
			return err
		}
		s.dec = d
	}
	s.count++
	pts := s.count * ptsStep
	s.times[pts] = time
	delete(s.times, pts-256*ptsStep) // frames that never came
	for {
		err := s.dec.Send(vidCtx, hwmediacodec.Packet{Data: data, PTS: pts, DTS: pts})
		if err != nil && !errors.Is(err, hwmediacodec.ErrAgain) {
			delete(s.times, pts)
			return err
		}
		sent := err == nil
		if sent {
			s.sent = vidNow()
		}
		for {
			f, err := s.dec.Receive(vidCtx)
			if errors.Is(err, hwmediacodec.ErrAgain) {
				break
			}
			if err != nil {
				return err
			}
			if !s.show(f, 0) {
				return nil
			}
		}
		if sent {
			return nil
		}
	}
}

// show delivers a decoded frame.
func (s *vidSession) show(f *hwmediacodec.Frame, flags uint32) bool {
	w, h := f.Width&^1, f.Height&^1
	if w < 16 || h < 16 || w > 8192 || h > 8192 {
		s.v.logf("video: picture size %dx%d is not supported", w, h)
		f.Release()
		return true
	}
	if n := w * h * 3 / 2; len(s.frame) != n {
		s.frame = make([]byte, n)
	}
	f.Width, f.Height = w, h
	video.PackNV12(s.frame, f)
	pts := f.PTS
	f.Release()
	return s.deliver(s.frame, w, h, s.takeTime(pts), flags)
}

// flush empties the codec. The last result is marked so; if there is none
// and the application asked for the flush, an empty buffer is.
func (s *vidSession) flush(asked bool) error {
	s.ending = asked
	defer func() { s.ending = false }()
	if s.v.enc {
		return s.flushEncoder()
	}
	var held *hwmediacodec.Frame
	if s.dec != nil {
		if err := s.dec.Flush(vidCtx); err != nil {
			return err
		}
		for {
			f, err := s.dec.Receive(vidCtx)
			if err == io.EOF || errors.Is(err, hwmediacodec.ErrAgain) {
				break
			}
			if held != nil && !s.show(held, 0) {
				if f != nil {
					f.Release()
				}
				return nil
			}
			held = f
			if err != nil {
				return err
			}
		}
	}
	if held != nil {
		s.show(held, bufLast)
		return nil
	}
	s.v.mu.Lock()
	s.v.next = [2]int{} // no buffer to announce it with; deliver will
	s.v.mu.Unlock()
	if asked {
		s.deliver(nil, 0, 0, [16]byte{}, bufLast)
	}
	return nil
}

// ---- encoding ----

func (s *vidSession) openEncoder(size [2]int, e vidEncoding) error {
	opts := []hwmediacodec.EncoderOption{
		hwmediacodec.WithTimeScale(1e6),
		hwmediacodec.WithFrameRate(float64(e.fps[0]) / float64(e.fps[1])),
		hwmediacodec.WithKeyframeInterval(e.gop),
	}
	if e.bitrate > 0 {
		opts = append(opts, hwmediacodec.WithBitrate(e.bitrate))
	}
	exact := opts[:len(opts):len(opts)]
	if s.codec == hwmediacodec.H264 {
		exact = append(exact, hwmediacodec.WithProfile(e.profile))
	}
	if e.cbr && e.bitrate > 0 {
		exact = append(exact, hwmediacodec.WithRateControl(hwmediacodec.CBR))
	}
	enc, err := hwmediacodec.NewEncoder(vidCtx, s.codec, size[0], size[1], exact...)
	if errors.Is(err, hwmediacodec.ErrUnsupported) && len(exact) > len(opts) {
		// Not every encoder has the profile or rate control mode.
		s.v.logf("video: %v; using the encoder's defaults", err)
		enc, err = hwmediacodec.NewEncoder(vidCtx, s.codec, size[0], size[1], opts...)
	}
	s.enc = enc
	return err
}

func (s *vidSession) encode(data []byte, raw vidFormat, size [2]int, e vidEncoding, time [16]byte, key bool) error {
	if len(data) < int(raw.size) {
		data = append(data, make([]byte, int(raw.size)-len(data))...)
	}
	if s.enc == nil {
		if err := s.openEncoder(size, e); err != nil {
			return err
		}
	}
	if raw.fourcc == fourYU12 {
		if len(s.scrap) != len(data) {
			s.scrap = make([]byte, len(data))
		}
		video.I420ToNV12(s.scrap, data, raw.w, raw.h)
		data = s.scrap
	}
	// The rate control wants real timestamps, which must increase.
	le := binary.LittleEndian
	pts := int64(le.Uint64(time[:]))*1e6 + int64(le.Uint64(time[8:]))
	if s.count > 0 && pts <= s.pts || pts < 0 || pts > 1<<50 {
		pts = s.pts + 1
	}
	s.pts = pts
	s.count++
	s.times[pts] = time
	y := raw.w * raw.h
	f := &hwmediacodec.Frame{
		Width: size[0], Height: size[1], Format: hwmediacodec.NV12,
		Planes: [][]byte{data[:y], data[y : y*3/2]}, Strides: []int{raw.w, raw.w},
		PTS: pts, ForceKeyframe: key,
	}
	for {
		err := s.enc.Send(vidCtx, f)
		if err != nil && !errors.Is(err, hwmediacodec.ErrAgain) {
			return err
		}
		sent := err == nil
		if sent {
			s.sent = vidNow()
		}
		for {
			p, err := s.enc.Receive(vidCtx)
			if errors.Is(err, hwmediacodec.ErrAgain) {
				break
			}
			if err != nil {
				return err
			}
			if !s.emit(p, 0) {
				return nil
			}
		}
		if sent {
			return nil
		}
	}
}

// emit delivers an encoded picture.
func (s *vidSession) emit(p hwmediacodec.Packet, flags uint32) bool {
	if p.Keyframe {
		flags |= bufKeyframe
	} else {
		flags |= bufPFrame
	}
	return s.deliver(p.Data, 0, 0, s.takeTime(p.PTS), flags)
}

func (s *vidSession) flushEncoder() error {
	var held *hwmediacodec.Packet
	if s.enc != nil {
		if err := s.enc.Flush(vidCtx); err != nil {
			return err
		}
		for {
			p, err := s.enc.Receive(vidCtx)
			if err == io.EOF || errors.Is(err, hwmediacodec.ErrAgain) {
				break
			}
			if err != nil {
				return err
			}
			if held != nil && !s.emit(*held, 0) {
				return nil
			}
			held = &p
		}
	}
	if held != nil {
		s.emit(*held, bufLast)
	} else {
		s.deliver(nil, 0, 0, [16]byte{}, bufLast)
	}
	return nil
}
