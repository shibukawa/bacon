package kernel

import (
	"errors"
	"io"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/hwmediacodec"
)

// gfTestMem is a block of the media transport: 4 KiB + 16 MiB + 16 MiB.
type gfTestMem []byte

const gfTestBlock = 4096 + 32<<20

func (b gfTestMem) ReadAt(p []byte, off uint64) error {
	if off > uint64(len(b)) || uint64(len(p)) > uint64(len(b))-off {
		return io.EOF
	}
	copy(p, b[off:])
	return nil
}

func (b gfTestMem) WriteAt(p []byte, off uint64) error {
	if off > uint64(len(b)) || uint64(len(p)) > uint64(len(b))-off {
		return io.EOF
	}
	copy(b[off:], p)
	return nil
}

// gfGuest does what MediaH264Decoder.cpp does, for one slot.
type gfGuest struct {
	t      *testing.T
	m      *gfMedia
	mem    gfTestMem
	typ    uint8
	slot   uint64
	handle uint64
}

func (g *gfGuest) base() uint64 { return g.slot << 20 }

func (g *gfGuest) send(op uint8, params ...uint64) {
	for i, p := range params {
		ble.PutUint64(g.mem[g.base()+uint64(8*i):], p)
	}
	g.m.handle(g.mem, uint64(len(g.mem)), uint64(g.typ)<<56|g.slot<<8|uint64(op))
}

func (g *gfGuest) ret(i int) uint64 { return ble.Uint64(g.mem[g.base()+256+uint64(8*i):]) }

func (g *gfGuest) init(version uint64, w, h int) {
	g.send(gfOpInit, version, uint64(w), uint64(h), uint64(w), uint64(h), 0)
	g.handle = g.ret(0)
	if g.handle == 0 {
		g.t.Fatal("InitContext gave no handle")
	}
}

func (g *gfGuest) decode(au []byte, pts uint64) {
	copy(g.mem[g.base()+4096:], au)
	g.send(gfOpDecode, g.handle, 4096, uint64(len(au)), pts)
	if n := g.ret(0); n != uint64(len(au)) {
		g.t.Errorf("DecodeImage consumed %d of %d bytes", n, len(au))
	}
	if code := int32(g.ret(1)); code != 0 {
		g.t.Errorf("DecodeImage: error %d", code)
	}
}

type gfImage struct {
	w, h int
	pts  uint64
	data []byte
}

// getImage returns nil when the host says there is no picture.
func (g *gfGuest) getImage(colorBuffer int64) *gfImage {
	g.send(gfOpGetImage, g.handle, 4096, uint64(colorBuffer))
	n := int32(g.ret(0))
	if n < 0 {
		if n != gfErrNoFrame {
			g.t.Errorf("GetImage: error %d", n)
		}
		return nil
	}
	img := &gfImage{w: int(uint32(g.ret(1))), h: int(uint32(g.ret(2))), pts: g.ret(3)}
	if int(n) != img.w*img.h*3/2 {
		g.t.Errorf("GetImage: size %d for %dx%d", n, img.w, img.h)
		return nil
	}
	if r := uint32(g.ret(5)); r != gfRangeLimited {
		g.t.Errorf("GetImage: range %d", r)
	}
	start := g.base() + 4096
	img.data = append([]byte(nil), g.mem[start:start+uint64(n)]...)
	return img
}

// gfTestStream encodes frames of one colour each (Y, U, V given) with the
// host's encoder, as Annex B access units in decode order. Frame i has the
// timestamp i*33333.
func gfTestStream(t *testing.T, c hwmediacodec.Codec, w, h int, colors [][3]byte, opts ...hwmediacodec.EncoderOption) []hwmediacodec.Packet {
	t.Helper()
	opts = append([]hwmediacodec.EncoderOption{hwmediacodec.WithTimeScale(1e6), hwmediacodec.WithFrameRate(30), hwmediacodec.WithBitrate(2_000_000)}, opts...)
	enc, err := hwmediacodec.NewEncoder(gfCtx, c, w, h, opts...)
	if errors.Is(err, hwmediacodec.ErrUnsupported) {
		t.Skipf("no %s encoder here: %v", c, err)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	var aus []hwmediacodec.Packet
	take := func() {
		for {
			p, err := enc.Receive(gfCtx)
			if errors.Is(err, hwmediacodec.ErrAgain) || err == io.EOF {
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			p.Data = append([]byte(nil), p.Data...)
			aus = append(aus, p)
		}
	}
	for i, col := range colors {
		y, uv := make([]byte, w*h), make([]byte, w*h/2)
		for j := range y {
			y[j] = col[0]
		}
		for j := 0; j < len(uv); j += 2 {
			uv[j], uv[j+1] = col[1], col[2]
		}
		f := &hwmediacodec.Frame{Width: w, Height: h, Format: hwmediacodec.NV12,
			Planes: [][]byte{y, uv}, Strides: []int{w, w}, PTS: int64(i) * 33333}
		for {
			err := enc.Send(gfCtx, f)
			take()
			if err == nil {
				break
			}
			if !errors.Is(err, hwmediacodec.ErrAgain) {
				t.Fatal(err)
			}
		}
	}
	if err := enc.Flush(gfCtx); err != nil {
		t.Fatal(err)
	}
	take()
	if len(aus) != len(colors) {
		t.Fatalf("%d access units for %d frames", len(aus), len(colors))
	}
	return aus
}

func near(a, b byte) bool { return int(a)-int(b) <= 6 && int(b)-int(a) <= 6 }

// checkPlanes looks at the middle of each plane of a picture laid out as
// the guest copies it: Y, U at w*h, V at w*h*5/4.
func checkPlanes(t *testing.T, img *gfImage, col [3]byte) {
	t.Helper()
	w, h := img.w, img.h
	y := img.data[(h/2)*w+w/2]
	u := img.data[w*h+(h/4)*(w/2)+w/4]
	v := img.data[w*h*5/4+(h/4)*(w/2)+w/4]
	if !near(y, col[0]) || !near(u, col[1]) || !near(v, col[2]) {
		t.Errorf("picture of pts %d: YUV %d %d %d, want about %v", img.pts, y, u, v, col)
	}
}

var gfTestColors = [][3]byte{{60, 90, 240}, {200, 160, 40}, {120, 128, 128}, {80, 200, 100}}

func gfTestDecode(t *testing.T, c hwmediacodec.Codec, typ uint8, opts ...hwmediacodec.EncoderOption) {
	const w, h = 320, 180 // not a multiple of 16 high: the picture is cropped
	var colors [][3]byte
	for i := 0; i < 12; i++ {
		colors = append(colors, gfTestColors[i/3])
	}
	aus := gfTestStream(t, c, w, h, colors, opts...)
	gfTestDecodeStream(t, typ, aus, colors, w, h)
}

// gfTestDecodeStream decodes aus (frame i of the colour colors[i]) in two
// decoders at once, and checks the pictures. Picture i has the i-th
// smallest timestamp of the encoder's: i*33333 from VideoToolbox, one frame
// later from Media Foundation's encoder when it makes B-frames.
func gfTestDecodeStream(t *testing.T, typ uint8, aus []hwmediacodec.Packet, colors [][3]byte, w, h int) {
	if !hostCodecs()[typ] {
		t.Skipf("the host has no hardware for codec type %d (%s)", typ, strings.Join(hostCodecs().names(), ","))
	}
	reordered := 0
	for i := 1; i < len(aus); i++ {
		if aus[i].PTS < aus[i-1].PTS {
			reordered++
		}
	}
	t.Logf("%d access units, %d before one of an earlier picture", len(aus), reordered)
	pts := make([]uint64, len(aus))
	for i, au := range aus {
		pts[i] = uint64(au.PTS)
	}
	slices.Sort(pts)
	m := newGfMedia(t.Logf, nil)
	defer m.close()
	mem := make(gfTestMem, gfTestBlock)

	// Two decoders at once, in the slots the guest gives the first two.
	var wg sync.WaitGroup
	for _, slot := range []uint64{0, 16} {
		g := &gfGuest{t: t, m: m, mem: mem, typ: typ, slot: slot}
		g.init(100, w, h)
		wg.Add(1)
		go func() {
			defer wg.Done()
			var got []*gfImage
			first := 0 // access units sent before the first picture came
			for i, au := range aus {
				g.decode(au.Data, uint64(au.PTS))
				if img := g.getImage(-1); img != nil {
					if len(got) == 0 {
						first = i + 1
					}
					got = append(got, img)
				}
			}
			// Codec2 has four H.264 frames on their way to bacon's
			// decoder, and waits for a picture before it sends more.
			if typ == gfCodecH264 && (first == 0 || first > 4) {
				t.Errorf("slot %d: the first picture came after %d access units", g.slot, first)
			}
			early := len(got)
			g.send(gfOpFlush, g.handle)
			for img := g.getImage(-1); img != nil; img = g.getImage(-1) {
				got = append(got, img)
			}
			t.Logf("slot %d: %d pictures before the flush, %d after", g.slot, early, len(got)-early)
			if len(got) != len(aus) {
				t.Errorf("slot %d: %d pictures from %d access units", g.slot, len(got), len(aus))
			}
			for i, img := range got {
				if img.w != w || img.h != h {
					t.Errorf("slot %d: picture %d is %dx%d", g.slot, i, img.w, img.h)
					continue
				}
				if img.pts != pts[i] {
					t.Errorf("slot %d: picture %d has pts %d, not %d", g.slot, i, img.pts, pts[i])
				}
				checkPlanes(t, img, colors[i])
			}
			g.send(gfOpDestroy, g.handle)
		}()
	}
	wg.Wait()
	if len(m.ctxs) != 0 {
		t.Errorf("%d decoders left after DestroyContext", len(m.ctxs))
	}
}

func TestGoldfishMediaH264(t *testing.T) { gfTestDecode(t, hwmediacodec.H264, gfCodecH264) }

// TestGoldfishMediaAV1 decodes testdata/av1-colors.ivf (SVT-AV1, 320x180,
// the colours of gfTestColors three frames each) as bacon's Codec2 decoder
// sends it, where the host has an AV1 decoder (Apple M3 and later): there
// is no AV1 encoder on the host to make one.
func TestGoldfishMediaAV1(t *testing.T) {
	if dec, err := hwmediacodec.NewDecoder(gfCtx, hwmediacodec.AV1); err != nil {
		t.Skipf("no AV1 decoder here: %v", err)
	} else {
		dec.Close()
	}
	b := av1Check
	// IVF: a header of 32 bytes, then frames of 12 bytes of header (size,
	// timestamp) and a temporal unit.
	var aus []hwmediacodec.Packet
	for at := int(ble.Uint16(b[6:])); at+12 <= len(b); {
		n := int(ble.Uint32(b[at:]))
		pts := int64(len(aus)) * 33333
		aus = append(aus, hwmediacodec.Packet{Data: b[at+12 : at+12+n], PTS: pts, DTS: pts})
		at += 12 + n
	}
	var colors [][3]byte
	for i := range aus {
		colors = append(colors, gfTestColors[i/3])
	}
	gfTestDecodeStream(t, gfCodecAV1, aus, colors, 320, 180)
}
func TestGoldfishMediaHEVC(t *testing.T) { gfTestDecode(t, hwmediacodec.HEVC, gfCodecHEVC) }

// With B-frames the pictures come out in display order all the same, here
// where the stream reorders by little.
func TestGoldfishMediaBFrames(t *testing.T) {
	gfTestDecode(t, hwmediacodec.H264, gfCodecH264, hwmediacodec.WithBFrames())
}

// In version 200 the picture goes to the guest's buffer, named by its id,
// if there is one; else to the shared memory.
func TestGoldfishMediaColorBuffer(t *testing.T) {
	const w, h = 128, 96
	aus := gfTestStream(t, hwmediacodec.H264, w, h, [][3]byte{gfTestColors[0], gfTestColors[0]})
	var rendered []uint32
	m := newGfMedia(t.Logf, func(id uint32, f *hwmediacodec.Frame) bool {
		if f.Width != w || f.Height != h || !nv12Fits(f, w, h) {
			t.Errorf("render %dx%d, strides %v", f.Width, f.Height, f.Strides)
		}
		uv := f.Planes[1][f.Strides[1]:]
		if !near(uv[0], gfTestColors[0][1]) || !near(uv[1], gfTestColors[0][2]) {
			t.Errorf("render: chroma %d %d", uv[0], uv[1])
		}
		rendered = append(rendered, id)
		return id == 7
	})
	defer m.close()
	g := &gfGuest{t: t, m: m, mem: make(gfTestMem, gfTestBlock), typ: gfCodecH264}
	g.init(200, w, h)
	for _, au := range aus {
		g.decode(au.Data, uint64(au.PTS))
	}
	g.send(gfOpFlush, g.handle)
	if img := g.getImage(7); img == nil {
		t.Fatal("no picture")
	}
	img := g.getImage(-1) // no buffer: the bytes
	if img == nil {
		t.Fatal("no second picture")
	}
	checkPlanes(t, img, gfTestColors[0])
	if len(rendered) != 1 || rendered[0] != 7 {
		t.Errorf("rendered into %v", rendered)
	}
}

// What the guest writes in the block may make the host do nothing, but
// never panic or write outside the block.
func TestGoldfishMediaRandom(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	m := newGfMedia(nil, nil)
	defer m.close()
	mem := make(gfTestMem, 4096+2<<20)
	for i := 0; i < 20000; i++ {
		typ := uint64(r.Intn(6))
		op := uint64(r.Intn(9))
		if op == gfOpDecode {
			op = gfOpGetImage // decoding random bytes opens decoders: slow
		}
		slot := uint64(r.Intn(4))
		if r.Intn(10) == 0 {
			slot = r.Uint64() >> 8
		}
		for p := 0; p < 8; p++ {
			v := r.Uint64()
			switch r.Intn(3) {
			case 0:
				v = uint64(r.Intn(4))
			case 1:
				v = uint64(r.Intn(1 << 22))
			}
			ble.PutUint64(mem[(slot%2)<<20+uint64(8*p):], v)
		}
		m.handle(mem, uint64(len(mem)), typ<<56|(slot&(1<<48-1))<<8|op)
	}
}

// The first ping names the sub-device: Media only. The type stays in the
// reply, which the guest takes for success.
func TestGoldfishASSubdevice(t *testing.T) {
	k := &Kernel{}
	ping := func(g *gfasFile, offset, metadata uint64) ([]byte, error) {
		b := make([]byte, gfasPingSize)
		ble.PutUint64(b[0:], offset)
		ble.PutUint64(b[16:], metadata)
		return b, g.ping(b)
	}
	g := k.openGoldfishAS().(*gfasFile)
	if _, err := ping(g, 0, 0); err != ENODEV { // Graphics
		t.Errorf("graphics: %v", err)
	}
	b, err := ping(g, 0, gfasMedia)
	if err != nil || ble.Uint64(b[16:]) != gfasMedia {
		t.Errorf("media: %v, metadata %d", err, ble.Uint64(b[16:]))
	}
	if _, err := ping(g, 1<<20, gfCodecH264<<56|gfOpInit); err != EINVAL { // no such block
		t.Errorf("ping without a block: %v", err)
	}
	g.Release()
}

// gfTestEncode encodes frames of the test colours through bacon's encoder
// operations, as c2.bacon.*.encoder sends them (NV12 or RGBA), and decodes
// the packets with the host's decoder.
func gfTestEncode(t *testing.T, c hwmediacodec.Codec, typ uint8, format uint64) {
	const w, h = 320, 192
	if !hostCodecs()[typ] {
		t.Skipf("the host has no hardware for codec type %d (%s)", typ, strings.Join(hostCodecs().names(), ","))
	}
	m := newGfMedia(t.Logf, nil)
	defer m.close()
	mem := make(gfTestMem, gfTestBlock)
	g := &gfGuest{t: t, m: m, mem: mem, typ: typ}
	g.send(gfOpEncInit, 1, w, h, 2_000_000, 30_000, 0, 0, 0)
	g.handle = g.ret(0)
	if g.handle == 0 {
		t.Fatal("EncInit gave no handle")
	}
	var packets []hwmediacodec.Packet
	take := func() {
		for {
			g.send(gfOpEncGetPacket, g.handle, 4096, 16<<20)
			n := int32(g.ret(0))
			if n < 0 {
				return
			}
			p := hwmediacodec.Packet{Data: append([]byte(nil), mem[4096:4096+int(n)]...), PTS: int64(g.ret(1)), DTS: int64(g.ret(3)), Keyframe: g.ret(2)&1 != 0}
			packets = append(packets, p)
		}
	}
	// For RGBA, colours of RGB (that the YUV ones are not all in), and the
	// YUV of them (BT.709, video range, as VideoToolbox converts RGB).
	rgb := [][3]float64{{200, 60, 60}, {60, 200, 60}, {60, 60, 200}, {128, 128, 128}}
	yuvOf := func(c [3]float64) [3]byte {
		r, g, b := c[0], c[1], c[2]
		return [3]byte{byte(16 + 0.183*r + 0.614*g + 0.062*b + 0.5), byte(128 - 0.101*r - 0.339*g + 0.439*b + 0.5),
			byte(128 + 0.439*r - 0.399*g - 0.040*b + 0.5)}
	}
	var colors [][3]byte
	for i := 0; i < 12; i++ {
		col := gfTestColors[i/3]
		if format != 0 {
			col = yuvOf(rgb[i/3])
		}
		colors = append(colors, col)
		var frame []byte
		if format == 0 {
			frame = make([]byte, w*h*3/2)
			for j := 0; j < w*h; j++ {
				frame[j] = col[0]
			}
			for j := w * h; j < len(frame); j += 2 {
				frame[j], frame[j+1] = col[1], col[2]
			}
		} else {
			c := rgb[i/3]
			r, gg, b := byte(c[0]), byte(c[1]), byte(c[2])
			frame = make([]byte, w*h*4)
			for j := 0; j < len(frame); j += 4 {
				frame[j], frame[j+1], frame[j+2], frame[j+3] = r, gg, b, 255
			}
		}
		copy(mem[4096:], frame)
		flags := uint64(0)
		if i == 0 {
			flags = 1
		}
		g.send(gfOpEncEncode, g.handle, 4096, uint64(len(frame)), uint64(i)*33333, flags, format)
		if code := int32(g.ret(0)); code != 0 {
			t.Fatalf("EncEncode: error %d", code)
		}
		take()
	}
	g.send(gfOpEncFlush, g.handle)
	take()
	g.send(gfOpEncDestroy, g.handle)
	if len(packets) != 12 || !packets[0].Keyframe {
		t.Fatalf("%d packets, the first a keyframe: %v", len(packets), len(packets) > 0 && packets[0].Keyframe)
	}
	dtyp := uint8(gfCodecH264)
	if c == hwmediacodec.HEVC {
		dtyp = gfCodecHEVC
	}
	gfTestDecodeStream(t, dtyp, packets, colors, w, h)
}

func TestGoldfishMediaEncodeH264(t *testing.T) { gfTestEncode(t, hwmediacodec.H264, gfCodecEncH264, 0) }
func TestGoldfishMediaEncodeHEVC(t *testing.T) { gfTestEncode(t, hwmediacodec.HEVC, gfCodecEncHEVC, 0) }
func TestGoldfishMediaEncodeRGBA(t *testing.T) { gfTestEncode(t, hwmediacodec.H264, gfCodecEncH264, 1) }

// A frame whose rows are longer than the picture (the decoder's strides)
// goes to the guest packed, as I420.
func TestGoldfishMediaStrides(t *testing.T) {
	const w, h, ys, cs = 4, 2, 8, 6
	f := &hwmediacodec.Frame{Width: w, Height: h, Format: hwmediacodec.NV12,
		Planes:  [][]byte{[]byte("abcd....efgh...."), []byte("1234..")},
		Strides: []int{ys, cs}}
	if !nv12Fits(f, w, h) {
		t.Fatal("does not fit")
	}
	dst := make([]byte, w*h*3/2)
	frameToGuestI420(dst, f)
	if got, want := string(dst), "abcdefgh1324"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	f.Planes[1] = f.Planes[1][:3]
	if nv12Fits(f, w, h) {
		t.Error("a short chroma plane fits")
	}
}
