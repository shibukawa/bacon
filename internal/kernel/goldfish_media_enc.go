package kernel

// Encoders of bacon's Codec2 HAL (c2.bacon.avc.encoder, c2.bacon.hevc.encoder,
// bacon-contrib's codec2-android) on the Media sub-device of
// /dev/goldfish_address_space, with hwmediacodec on the host's hardware.
// The emulator has no encoders: the codec types (5 H.264, 6 HEVC) and the
// operations are bacon's own, in the slots and parameters of the decoders:
//
//	EncInit     in: version (1), width, height, bitrate (bits per second),
//	            frame rate (frames per 1000 s), keyframe interval (frames;
//	            0 the host's), rate control (0 VBR, 1 CBR), profile (0 the
//	            host's, 1 baseline, 2 main, 3 high)   out: [0] handle
//	EncDestroy  in: handle
//	EncEncode   in: handle, offset, size, pts, flags (1 a keyframe), format
//	            (0 NV12, 1 RGBA, 2 BGRA; tightly packed)   out: [0] int error
//	EncGetPacket in: handle, offset, room   out: [0] int size or error (-1 no
//	            packet), [8] pts, [16] flags (1 a keyframe), [24] dts
//	EncFlush    in: handle (the encoder gives out what it holds)
//
// The packets are Annex B access units in decode order, the parameter sets
// before each keyframe (VideoToolbox's, as hwmediacodec gives them). The
// encoder is made at the first frame, for its format.

import (
	"errors"
	"io"
	"sync"

	"github.com/shibukawa/hwmediacodec"
)

const (
	gfCodecEncH264 = 5 // bacon's own (c2.bacon.avc.encoder)
	gfCodecEncHEVC = 6 // bacon's own (c2.bacon.hevc.encoder)

	gfOpEncInit      = 0
	gfOpEncDestroy   = 1
	gfOpEncEncode    = 2
	gfOpEncGetPacket = 3
	gfOpEncFlush     = 4

	gfEncMaxPackets = 64 // waiting for EncGetPacket, of one encoder
)

// gfEncoder is one encoder of the guest.
type gfEncoder struct {
	mu      sync.Mutex
	codec   hwmediacodec.Codec
	typ     uint8
	w, h    int
	opts    []hwmediacodec.EncoderOption
	format  hwmediacodec.PixelFormat
	enc     hwmediacodec.Encoder
	failed  bool
	packets []hwmediacodec.Packet
	lastPTS int64
	started bool
	errors  int
}

func isEncoder(typ uint8) bool { return typ == gfCodecEncH264 || typ == gfCodecEncHEVC }

// handleEncoder runs an operation of an encoder; param and ret are those of
// handle.
func (m *gfMedia) handleEncoder(mem gfMem, size, base uint64, typ, op uint8, param func(int) uint64, ret func(...uint64)) {
	if op == gfOpEncInit {
		ret(m.newEncoder(typ, param))
		return
	}
	id := param(0)
	m.mu.Lock()
	e := m.encs[id]
	if op == gfOpEncDestroy {
		delete(m.encs, id)
	}
	m.mu.Unlock()
	if e == nil || e.typ != typ {
		if op == gfOpEncGetPacket {
			ret(neg(gfErrNoFrame))
		} else if op == gfOpEncEncode {
			ret(neg(gfErrInitFailed))
		}
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	switch op {
	case gfOpEncDestroy:
		e.close()
	case gfOpEncEncode:
		off, n, pts, flags, format := param(1), param(2), param(3), param(4), param(5)
		if off > size-base || n > size-base-off || n > gfTestMaxFrame {
			ret(neg(gfErrInitFailed))
			return
		}
		data := make([]byte, n)
		if mem.ReadAt(data, base+off) != nil {
			ret(neg(gfErrInitFailed))
			return
		}
		ret(neg(e.encode(m, data, int64(pts), flags&1 != 0, format)))
	case gfOpEncGetPacket:
		off, room := param(1), param(2)
		if len(e.packets) == 0 {
			ret(neg(gfErrNoFrame))
			return
		}
		p := e.packets[0]
		if off > size-base || uint64(len(p.Data)) > size-base-off || uint64(len(p.Data)) > room {
			m.warn("bigpacket", "%v: a packet of %d bytes does not fit in the guest's memory", e.codec, len(p.Data))
			e.packets = e.packets[1:]
			ret(neg(gfErrNoFrame))
			return
		}
		if mem.WriteAt(p.Data, base+off) != nil {
			ret(neg(gfErrNoFrame))
			return
		}
		e.packets[0] = hwmediacodec.Packet{}
		e.packets = e.packets[1:]
		var fl uint64
		if p.Keyframe {
			fl |= 1
		}
		ret(uint64(len(p.Data)), uint64(p.PTS), fl, uint64(p.DTS))
	case gfOpEncFlush:
		e.flush(m)
	}
}

// gfTestMaxFrame bounds a frame of input: RGBA of 4096x4096.
const gfTestMaxFrame = 4096 * 4096 * 4

func (m *gfMedia) newEncoder(typ uint8, param func(int) uint64) uint64 {
	c := hwmediacodec.H264
	if typ == gfCodecEncHEVC {
		c = hwmediacodec.HEVC
	}
	w, h := int(param(1)), int(param(2))
	if w < 16 || h < 16 || w > 4096 || h > 4096 {
		return 0
	}
	opts := []hwmediacodec.EncoderOption{hwmediacodec.WithTimeScale(1e6)}
	if br := param(3); br > 0 && br < 1<<31 {
		opts = append(opts, hwmediacodec.WithBitrate(int(br)))
	}
	if fr := param(4); fr > 0 && fr <= 480_000 {
		opts = append(opts, hwmediacodec.WithFrameRate(float64(fr)/1000))
	}
	if ki := param(5); ki > 0 && ki < 1<<31 {
		opts = append(opts, hwmediacodec.WithKeyframeInterval(int(ki)))
	}
	if param(6) == 1 {
		opts = append(opts, hwmediacodec.WithRateControl(hwmediacodec.CBR))
	}
	switch param(7) {
	case 1:
		opts = append(opts, hwmediacodec.WithProfile(hwmediacodec.ProfileBaseline))
	case 2:
		opts = append(opts, hwmediacodec.WithProfile(hwmediacodec.ProfileMain))
	case 3:
		opts = append(opts, hwmediacodec.WithProfile(hwmediacodec.ProfileHigh))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.ctxs)+len(m.encs) >= gfMaxContexts {
		return 0
	}
	m.next++
	m.encs[m.next] = &gfEncoder{codec: c, typ: typ, w: w, h: h, opts: opts}
	return m.next
}

func (e *gfEncoder) close() {
	if e.enc != nil {
		e.enc.Close()
		e.enc = nil
	}
	e.packets, e.started = nil, false
}

// encode sends a frame, opening the encoder for its format at the first.
func (e *gfEncoder) encode(m *gfMedia, data []byte, pts int64, key bool, format uint64) int {
	var pf hwmediacodec.PixelFormat
	var f *hwmediacodec.Frame
	switch format {
	case 0:
		ys := e.w * e.h
		if len(data) < ys+ys/2 {
			return gfErrInitFailed
		}
		pf = hwmediacodec.NV12
		f = &hwmediacodec.Frame{Planes: [][]byte{data[:ys], data[ys : ys+ys/2]}, Strides: []int{e.w, e.w}}
	case 1, 2:
		if len(data) < e.w*e.h*4 {
			return gfErrInitFailed
		}
		pf = hwmediacodec.RGBA
		if format == 2 {
			pf = hwmediacodec.BGRA
		}
		f = &hwmediacodec.Frame{Planes: [][]byte{data[:e.w*e.h*4]}, Strides: []int{e.w * 4}}
	default:
		return gfErrInitFailed
	}
	f.Width, f.Height, f.Format, f.PTS, f.ForceKeyframe = e.w, e.h, pf, pts, key
	if e.failed {
		return gfErrInitFailed
	}
	if e.enc != nil && e.format != pf {
		e.flush(m) // a new format of input: a new encoder
		e.enc.Close()
		e.enc = nil
	}
	if e.enc == nil {
		enc, err := hwmediacodec.NewEncoder(gfCtx, e.codec, e.w, e.h,
			append([]hwmediacodec.EncoderOption{hwmediacodec.WithInputFormat(pf)}, e.opts...)...)
		if err != nil {
			m.warn("open enc "+e.codec, "%v encoder: %v", e.codec, err)
			e.failed = true
			return gfErrInitFailed
		}
		e.enc, e.format = enc, pf
	}
	// The encoder wants increasing timestamps.
	if e.started && pts <= e.lastPTS {
		f.PTS = e.lastPTS + 1
	}
	e.lastPTS, e.started = f.PTS, true
	for tries := 0; ; tries++ {
		err := e.enc.Send(gfCtx, f)
		e.collect(m)
		if err == nil {
			return 0
		}
		if !errors.Is(err, hwmediacodec.ErrAgain) || tries >= 1000 {
			if e.errors++; e.errors <= 3 {
				m.logf("%v encoder: %v", e.codec, err)
			}
			return gfErrInitFailed
		}
	}
}

// collect keeps the packets that are ready.
func (e *gfEncoder) collect(m *gfMedia) {
	for {
		p, err := e.enc.Receive(gfCtx)
		if err != nil {
			if !errors.Is(err, hwmediacodec.ErrAgain) && err != io.EOF {
				m.logf("%v encoder: %v", e.codec, err)
			}
			return
		}
		if len(e.packets) >= gfEncMaxPackets {
			e.packets[0] = hwmediacodec.Packet{}
			e.packets = e.packets[1:] // the guest does not take them
		}
		e.packets = append(e.packets, p)
	}
}

// flush has the encoder give out what it holds; the next frame starts a
// new stream (a keyframe).
func (e *gfEncoder) flush(m *gfMedia) {
	if e.enc == nil {
		return
	}
	if err := e.enc.Flush(gfCtx); err != nil {
		m.logf("%v encoder: %v", e.codec, err)
		return
	}
	e.collect(m)
}
