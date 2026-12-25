package kernel

// The host side of the Android Emulator's media codecs ("Media" sub-device
// of /dev/goldfish_address_space), on hwmediacodec: the guest's Codec2
// decoders (device/generic/goldfish-opengl system/codecs/c2/decoders) send
// the bitstream and get pictures back through a block of shared memory.
//
// The guest library (goldfish_media_utils.cpp) has one block per process,
// 4 KiB + 16 MiB + 16 MiB, and gives each decoder a slot of it at a
// multiple of 1 MiB. A ping's metadata is
//
//	codec type << 56 | slot << 8 | operation
//
// and the slot's first 256 bytes hold the parameters (u64 each), the next
// ones what the host returns. Offsets in the parameters are from the slot;
// the decoders put the input at 4 KiB, and get the picture back there too.
//
// H.264 and HEVC (MediaH264Decoder.cpp, MediaHevcDecoder.cpp):
//
//	InitContext   in: version (100 copy to the guest, 200 host color
//	              buffer), width, height, out width, out height, pixel
//	              format (0 YUV420P)      out: [0] host handle
//	DestroyContext in: handle
//	DecodeImage   in: handle, offset, size, pts
//	              out: [0] bytes consumed, [8] int error
//	GetImage      in: handle, offset, color buffer id (version 200; -1)
//	              out: [0] int size or error (-1 no frame), [8] width,
//	              [16] height, [24] pts, [32] primaries, [40] range,
//	              [48] transfer, [56] matrix (ISO/IEC 23091-2 codes)
//	Flush         in: handle (the decoder gives out what it holds)
//	Reset         in: handle, width, height, out width, out height, format
//	SendMetadata  in: handle, type, primaries, range, transfer (ignored)
//
// The picture is YUV 4:2:0 planar (I420), tightly packed: Y w*h, U from
// w*h, V from w*h*5/4, rows of w and w/2 bytes. In version 200 the guest
// gives the host its output buffer (a gralloc buffer) to draw into instead:
// with minigbm, the virtio-gpu resource of the buffer (RESOURCE_INFO on
// renderD128), which here is a dumb buffer of the screen's KMS device
// (kms.go): the host writes NV12 into it, as minigbm lays it out.
//
// VP8 and VP9 (goldfish_vpx_impl.cpp) have no decoder in hwmediacodec: their
// GetImage says there is no frame.
//
// AV1 is bacon's own type (4), which the emulator has not: the decoder of
// bacon's Codec2 HAL (c2.bacon.av1.decoder, bacon-contrib's codec2-android)
// sends temporal units with the operations of H.264 and HEVC, and gets the
// pictures back in display order (AV1 has no reordering to undo).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/shibukawa/hwmediacodec"
)

const (
	gfCodecVP8  = 0
	gfCodecVP9  = 1
	gfCodecH264 = 2
	gfCodecHEVC = 3
	gfCodecAV1  = 4 // bacon's own (c2.bacon.av1.decoder)

	gfOpInit     = 0
	gfOpDestroy  = 1
	gfOpDecode   = 2
	gfOpGetImage = 3
	gfOpFlush    = 4
	gfOpReset    = 5
	gfOpMetadata = 6

	gfParams    = 256 // 32 parameters
	gfReturn    = 256 // where the return values are, from the slot
	gfReturnLen = 64
	gfMaxInput  = 16 << 20

	gfErrNoFrame    = -1
	gfErrInitFailed = -2

	gfMaxContexts = 64 // decoders of one open file
	gfMaxFrames   = 32 // pictures waiting for GetImage, of one decoder

	// Colour codes for GetImage: hwmediacodec does not tell the stream's,
	// so they are unspecified; the pictures are video range (as
	// VideoToolbox gives them).
	gfColorUnspecified = 2
	gfRangeLimited     = 1
)

// gfMem is the memory of a block.
type gfMem interface {
	ReadAt(p []byte, off uint64) error
	WriteAt(p []byte, off uint64) error
}

// gfRender draws a decoded NV12 picture (of even size, rows of the frame's
// strides) into the buffer the guest named by a color buffer id. It reports
// whether there is such a buffer.
type gfRender func(id uint32, f *hwmediacodec.Frame) bool

// gfMedia is the Media sub-device of one open file: its decoders, by the
// handle the host gave them.
type gfMedia struct {
	logf   func(string, ...any)
	render gfRender

	mu     sync.Mutex
	next   uint64
	ctxs   map[uint64]*gfDecoder
	encs   map[uint64]*gfEncoder // bacon's own (goldfish_media_enc.go)
	warned map[string]bool
	codecs gfCodecSet // what the host serves (goldfish_media_caps.go)
}

// gfDecoder is one decoder of the guest (H.264 or HEVC).
type gfDecoder struct {
	mu      sync.Mutex
	codec   hwmediacodec.Codec
	typ     uint8
	version uint32
	dec     hwmediacodec.Decoder
	failed  bool      // the host has no decoder for the codec
	ordered bool      // the host's decoder gives pictures in display order
	frames  []gfFrame // for GetImage
	held    []gfFrame // decoded, in pts order, waiting for those before them
	depth   int       // how many are held
	last    uint64    // pts of the last picture given out
	out     bool      // whether one was
	frame   []byte    // scratch
	errors  int
}

// The decoders give out pictures in decode order, and the host puts them in
// display order, by their timestamps: it holds back a few. Not as many as
// a stream might need (hwmediacodec's own reordering holds back up to the
// DPB's size when the stream does not say less): the guest has no more
// than four frames on their way for H.264 (Codec2's smoothness factor; the
// component tells of no output delay) and twelve for HEVC (an output
// delay of 8), and waits for pictures before it sends more. A picture that
// comes after a later one was given out holds back one more from then on.
// A decoder that puts its pictures in display order itself (Media
// Foundation's, whose own reordering takes two pictures in low-latency mode)
// has none held back here: with both, the first picture of a stream with
// B-frames came after the fourth frame, and Chrome's video stayed black.
const (
	gfDepthStart   = 2
	gfDepthMaxH264 = 3
	gfDepthMaxHEVC = 8
)

// gfFrame is a decoded picture as the decoder gave it out: the decoders'
// frames are in memory of their own pools, not the GPU's, so holding them
// back for reordering costs nothing, and the picture is copied once, into
// the guest, when it goes out.
type gfFrame struct {
	pts uint64
	f   *hwmediacodec.Frame
}

// release gives the picture's memory back to the decoder.
func (p gfFrame) release() {
	if p.f != nil {
		p.f.Release()
	}
}

func releaseFrames(fs []gfFrame) {
	for _, p := range fs {
		p.release()
	}
}

func newGfMedia(logf func(string, ...any), render gfRender) *gfMedia {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &gfMedia{logf: logf, render: render, ctxs: map[uint64]*gfDecoder{}, encs: map[uint64]*gfEncoder{},
		warned: map[string]bool{}, codecs: hostCodecs()}
}

// warn logs once for each open file.
func (m *gfMedia) warn(key, format string, args ...any) {
	m.mu.Lock()
	seen := m.warned[key]
	m.warned[key] = true
	m.mu.Unlock()
	if !seen {
		m.logf(format, args...)
	}
}

var gfCtx = context.Background()

// handle runs one operation on the block mem (size bytes).
func (m *gfMedia) handle(mem gfMem, size, metadata uint64) {
	typ, op := uint8(metadata>>56), uint8(metadata)
	slot := metadata << 8 >> 16
	if slot >= size>>20 {
		return
	}
	base := slot << 20
	if base+gfReturn+gfReturnLen > size {
		return
	}
	var pb [gfParams]byte
	if mem.ReadAt(pb[:], base) != nil {
		return
	}
	param := func(i int) uint64 { return ble.Uint64(pb[8*i:]) }
	ret := func(vals ...uint64) {
		b := make([]byte, 8*len(vals))
		for i, v := range vals {
			ble.PutUint64(b[8*i:], v)
		}
		mem.WriteAt(b, base+gfReturn)
	}

	// A codec that the host has not: Android was not told of it, and the
	// guest gets no context (handle 0) if it asks all the same.
	// (gfOpEncInit is gfOpInit.)
	known := isEncoder(typ) || typ == gfCodecH264 || typ == gfCodecHEVC || typ == gfCodecAV1
	if known && op == gfOpInit && !m.codecs[typ] {
		m.warn(fmt.Sprintf("nohw%d", typ), "codec type %d has no hardware on this host", typ)
		ret(0)
		return
	}
	if isEncoder(typ) {
		m.handleEncoder(mem, size, base, typ, op, param, ret)
		return
	}
	switch typ {
	case gfCodecVP8, gfCodecVP9:
		m.warn("vpx", "VP8 and VP9 have no decoder here")
		if op == gfOpGetImage {
			ret(neg(gfErrNoFrame))
		}
		return
	case gfCodecH264, gfCodecHEVC, gfCodecAV1:
	default:
		m.warn("codec", "codec type %d is not known", typ)
		return
	}

	if op == gfOpInit {
		id := m.newDecoder(typ, uint32(param(0)))
		ret(id)
		return
	}
	id := param(0)
	m.mu.Lock()
	d := m.ctxs[id]
	if op == gfOpDestroy {
		delete(m.ctxs, id)
	}
	m.mu.Unlock()
	if d == nil || d.typ != typ {
		if op == gfOpGetImage {
			ret(neg(gfErrNoFrame))
		}
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	switch op {
	case gfOpDestroy:
		d.close()
	case gfOpReset:
		d.close()
		d.failed, d.errors = false, 0
	case gfOpDecode:
		off, n, pts := param(1), param(2), param(3)
		if n > gfMaxInput || off > size-base || n > size-base-off {
			ret(n, neg(gfErrInitFailed))
			return
		}
		data := make([]byte, n)
		if mem.ReadAt(data, base+off) != nil {
			ret(n, neg(gfErrInitFailed))
			return
		}
		code := d.decode(m, data, pts)
		ret(n, neg(code)) // all of it is taken, always: the guest loops until it is
	case gfOpGetImage:
		cb := int32(-1)
		if d.version >= 200 {
			cb = int32(uint32(param(2)))
		}
		if len(d.frames) == 0 {
			ret(neg(gfErrNoFrame))
			return
		}
		pic := d.frames[0]
		d.frames[0] = gfFrame{}
		d.frames = d.frames[1:]
		defer pic.release()
		f := pic.f
		n := f.Width * f.Height * 3 / 2
		if cb <= 0 || m.render == nil || !m.render(uint32(cb), f) {
			off := param(1)
			if off > size-base || uint64(n) > size-base-off {
				m.warn("big", "a picture of %dx%d does not fit in the guest's memory", f.Width, f.Height)
				ret(neg(gfErrNoFrame))
				return
			}
			if len(d.frame) != n {
				d.frame = make([]byte, n)
			}
			frameToGuestI420(d.frame, f)
			if mem.WriteAt(d.frame, base+off) != nil {
				ret(neg(gfErrNoFrame))
				return
			}
		}
		ret(uint64(n), uint64(f.Width), uint64(f.Height), pic.pts,
			gfColorUnspecified, gfRangeLimited, gfColorUnspecified, gfColorUnspecified)
	case gfOpFlush:
		d.flush(m)
	case gfOpMetadata:
	}
}

func neg(v int) uint64 { return uint64(int64(v)) }

func (m *gfMedia) newDecoder(typ uint8, version uint32) uint64 {
	c := hwmediacodec.H264
	switch typ {
	case gfCodecHEVC:
		c = hwmediacodec.HEVC
	case gfCodecAV1:
		c = hwmediacodec.AV1
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.ctxs) >= gfMaxContexts {
		return 0
	}
	m.next++
	d := &gfDecoder{codec: c, typ: typ, version: version}
	d.depth = d.startDepth()
	m.ctxs[m.next] = d
	return m.next
}

func (m *gfMedia) close() {
	m.mu.Lock()
	ctxs, encs := m.ctxs, m.encs
	m.ctxs, m.encs = map[uint64]*gfDecoder{}, map[uint64]*gfEncoder{}
	m.mu.Unlock()
	for _, d := range ctxs {
		d.mu.Lock()
		d.close()
		d.mu.Unlock()
	}
	for _, e := range encs {
		e.mu.Lock()
		e.close()
		e.mu.Unlock()
	}
}

func (d *gfDecoder) close() {
	if d.dec != nil {
		d.dec.Close()
		d.dec = nil
	}
	d.ordered = false
	releaseFrames(d.frames)
	releaseFrames(d.held)
	d.frames, d.held, d.out, d.depth = nil, nil, false, d.startDepth()
}

// startDepth is how many pictures are held back for reordering at first:
// none for AV1, whose decoder gives them in display order, and none for a
// decoder that orders them itself.
func (d *gfDecoder) startDepth() int {
	if d.typ == gfCodecAV1 || d.ordered {
		return 0
	}
	return gfDepthStart
}

// decode sends an access unit (or parameter sets) to the decoder, opened at
// the first, and keeps the pictures that come out.
func (d *gfDecoder) decode(m *gfMedia, data []byte, pts uint64) int {
	if d.failed {
		return gfErrInitFailed
	}
	if d.dec == nil {
		dec, err := hwmediacodec.NewDecoder(gfCtx, d.codec, hwmediacodec.WithTimeScale(1e6),
			hwmediacodec.WithDecodeOrder(), hwmediacodec.WithSoftwareFallback())
		if err != nil {
			m.warn("open "+d.codec, "%v", err)
			d.failed = true
			return gfErrInitFailed
		}
		d.dec = dec
		// WithDecodeOrder has no effect on a decoder that orders the
		// pictures itself, which says so.
		if o, ok := dec.(interface{ OutputsDisplayOrder() bool }); ok && o.OutputsDisplayOrder() {
			d.ordered = true
			d.depth = d.startDepth()
		}
	}
	for tries := 0; ; tries++ {
		err := d.dec.Send(gfCtx, hwmediacodec.Packet{Data: data, PTS: int64(pts), DTS: int64(pts)})
		if err != nil && !errors.Is(err, hwmediacodec.ErrAgain) {
			// A broken access unit; the next may do.
			if d.errors++; d.errors <= 3 {
				m.logf("%v: %v", d.codec, err)
			}
			return 0
		}
		got := d.collect(m)
		if err == nil {
			return 0
		}
		if tries >= 1000 {
			m.warn("stuck", "%v: the decoder takes no more input", d.codec)
			return 0
		}
		if !got {
			time.Sleep(time.Millisecond)
		}
	}
}

// collect keeps the pictures that are ready. It reports whether there were
// any.
func (d *gfDecoder) collect(m *gfMedia) bool {
	got := false
	for {
		f, err := d.dec.Receive(gfCtx)
		if err != nil {
			if !errors.Is(err, hwmediacodec.ErrAgain) && err != io.EOF {
				m.logf("%v: %v", d.codec, err)
			}
			return got
		}
		got = true
		d.keep(m, f)
	}
}

// keep queues a picture for GetImage, cut to an even size (as the guest
// copies it). The frame is the decoder's until it goes out.
func (d *gfDecoder) keep(m *gfMedia, f *hwmediacodec.Frame) {
	w, h := f.Width&^1, f.Height&^1
	if w < 2 || h < 2 || w > 8192 || h > 8192 || f.Format != hwmediacodec.NV12 || !nv12Fits(f, w, h) {
		m.warn("size", "%v: a picture of %dx%d is not supported", d.codec, f.Width, f.Height)
		f.Release()
		return
	}
	f.Width, f.Height = w, h
	pic := gfFrame{pts: uint64(f.PTS), f: f}
	if d.out && pic.pts < d.last {
		// Late: it goes out now, and the next ones wait longer.
		max := gfDepthMaxH264
		switch d.typ {
		case gfCodecHEVC:
			max = gfDepthMaxHEVC
		case gfCodecAV1:
			max = 0
		}
		d.depth = min(d.depth+1, max)
		d.give(pic)
		return
	}
	i := len(d.held)
	for i > 0 && d.held[i-1].pts > pic.pts {
		i--
	}
	d.held = append(d.held, gfFrame{})
	copy(d.held[i+1:], d.held[i:])
	d.held[i] = pic
	for len(d.held) > d.depth {
		d.give(d.held[0])
		d.held[0] = gfFrame{}
		d.held = d.held[1:]
	}
}

// give queues a picture for GetImage.
func (d *gfDecoder) give(pic gfFrame) {
	if len(d.frames) >= gfMaxFrames {
		d.frames[0].release()
		d.frames[0] = gfFrame{}
		d.frames = d.frames[1:] // the guest does not take them
	}
	d.frames = append(d.frames, pic)
	if !d.out || pic.pts > d.last {
		d.last = pic.pts
	}
	d.out = true
}

// flush has the decoder give out the pictures it holds back (for
// reordering). It can be used again after.
func (d *gfDecoder) flush(m *gfMedia) {
	if d.dec == nil {
		return
	}
	if err := d.dec.Flush(gfCtx); err != nil {
		m.logf("%v: %v", d.codec, err)
	} else {
		d.collect(m)
	}
	for _, pic := range d.held {
		d.give(pic)
	}
	d.held = nil
	d.out = false // the stream may start again, from its beginning
}

// nv12Fits reports whether f's two planes hold a picture of w x h.
func nv12Fits(f *hwmediacodec.Frame, w, h int) bool {
	if len(f.Planes) < 2 || len(f.Strides) < 2 {
		return false
	}
	for p, rows := range []int{h, h / 2} {
		s := f.Strides[p]
		if s < w || len(f.Planes[p]) < s*(rows-1)+w {
			return false
		}
	}
	return true
}

// frameToGuestI420 lays out an NV12 picture as the guest copies it from
// (C2GoldfishAvcDec::copyImageData): Y, then U at w*h and V at w*h*5/4,
// rows of w/2.
func frameToGuestI420(dst []byte, f *hwmediacodec.Frame) {
	w, h := f.Width, f.Height
	for r := 0; r < h; r++ {
		copy(dst[r*w:(r+1)*w], f.Planes[0][r*f.Strides[0]:])
	}
	y, cw := w*h, w/2
	for r := 0; r < h/2; r++ {
		uv := f.Planes[1][r*f.Strides[1] : r*f.Strides[1]+w]
		u, v := dst[y+r*cw:y+(r+1)*cw], dst[y*5/4+r*cw:y*5/4+(r+1)*cw]
		for i := range u {
			u[i], v[i] = uv[2*i], uv[2*i+1]
		}
	}
}
