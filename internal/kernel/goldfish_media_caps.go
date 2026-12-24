package kernel

// The codecs of the goldfish media device are those of the host's hardware:
// bacon asks hwmediacodec what this machine has (Probe), serves only those,
// and tells Android through its boot parameters. Android then lists only
// them, and apps go to their other decoders (or encoders) for the rest, as
// they would on a phone without them: a Mac without an AV1 decoder (M1, M2)
// has no c2.bacon.av1.decoder.
//
//	androidboot.qemu.hwcodec.<avcdec|hevcdec>=2  the emulator's decoders (the
//	                                             goldfish Codec2 service)
//	androidboot.bacon.codecs=avcdec,...          bacon's Codec2 HAL ("none"
//	                                             when there are none)
//
// BACON_MEDIA_CODECS (avcdec,hevcdec,av1dec,avcenc,hevcenc; "none") keeps
// only those of the host's codecs, to turn some off or to try a host
// without them.

import (
	"context"
	_ "embed"
	"encoding/binary"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/shibukawa/hwmediacodec"
)

// gfHostCodec is a codec of the device, by its name in the boot parameters.
type gfHostCodec struct {
	name  string
	codec hwmediacodec.Codec
	dir   hwmediacodec.Direction
	typ   uint8
}

var gfHostCodecs = []gfHostCodec{
	{"avcdec", hwmediacodec.H264, hwmediacodec.Decode, gfCodecH264},
	{"hevcdec", hwmediacodec.HEVC, hwmediacodec.Decode, gfCodecHEVC},
	{"av1dec", hwmediacodec.AV1, hwmediacodec.Decode, gfCodecAV1},
	{"avcenc", hwmediacodec.H264, hwmediacodec.Encode, gfCodecEncH264},
	{"hevcenc", hwmediacodec.HEVC, hwmediacodec.Encode, gfCodecEncHEVC},
}

// gfCodecSet is the codec types that the host serves.
type gfCodecSet map[uint8]bool

// hostCodecs probes the host once: the codecs that a hardware engine serves.
var hostCodecs = sync.OnceValue(func() gfCodecSet {
	set := gfCodecSet{}
	caps, _ := hwmediacodec.Probe(gfCtx) // what it found before an error stands
	for _, c := range caps {
		if !c.Hardware {
			continue
		}
		for _, h := range gfHostCodecs {
			if h.codec == c.Codec && h.dir == c.Direction {
				set[h.typ] = true
			}
		}
	}
	// Some say they have an AV1 decoder and give no pictures (the Macs of
	// GitHub's runners, virtual machines on an M1): it decodes a little
	// stream before it counts.
	if set[gfCodecAV1] && !decodes(hwmediacodec.AV1, av1Check) {
		delete(set, gfCodecAV1)
	}
	return set.only(os.Getenv("BACON_MEDIA_CODECS"))
})

// av1Check is 12 frames of AV1 in IVF, 320x180.
//
//go:embed av1check.ivf
var av1Check []byte

// decodes reports whether the host's hardware decoder of c gives a picture
// of the IVF stream ivf.
func decodes(c hwmediacodec.Codec, ivf []byte) bool {
	ctx, cancel := context.WithTimeout(gfCtx, 3*time.Second)
	defer cancel()
	dec, err := hwmediacodec.NewDecoder(ctx, c, hwmediacodec.WithTimeScale(1e6))
	if err != nil {
		return false
	}
	defer dec.Close()
	got := 0
	take := func() {
		for {
			f, err := dec.Receive(ctx)
			if err != nil {
				return
			}
			if f.Width > 0 && f.Height > 0 {
				got++
			}
			f.Release()
		}
	}
	if len(ivf) < 32 {
		return false
	}
	for at, i := int(binary.LittleEndian.Uint16(ivf[6:])), 0; at+12 <= len(ivf); i++ {
		n := int(binary.LittleEndian.Uint32(ivf[at:]))
		if at+12+n > len(ivf) {
			break
		}
		pts := int64(i) * 33333
		for tries := 0; ; tries++ {
			err := dec.Send(ctx, hwmediacodec.Packet{Data: ivf[at+12 : at+12+n], PTS: pts, DTS: pts})
			take()
			if !errors.Is(err, hwmediacodec.ErrAgain) || tries > 100 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		at += 12 + n
	}
	if dec.Flush(ctx) == nil {
		take()
	}
	return got > 0
}

// only keeps the codecs that list names; all of them when list is empty.
func (s gfCodecSet) only(list string) gfCodecSet {
	if strings.TrimSpace(list) == "" {
		return s
	}
	keep := map[string]bool{}
	for _, n := range strings.Split(list, ",") {
		keep[strings.TrimSpace(n)] = true
	}
	out := gfCodecSet{}
	for _, h := range gfHostCodecs {
		if s[h.typ] && keep[h.name] {
			out[h.typ] = true
		}
	}
	return out
}

// names are the boot parameters' names of the codecs in s, in the order of
// gfHostCodecs.
func (s gfCodecSet) names() []string {
	var out []string
	for _, h := range gfHostCodecs {
		if s[h.typ] {
			out = append(out, h.name)
		}
	}
	return out
}

// mediaBootconfig is Android's bootconfig with the codecs of codecs on: the
// emulator's Codec2 service (goldfish) offers a decoder only where
// ro.boot.qemu.hwcodec.<name> is 2, and bacon's offers those that
// ro.boot.bacon.codecs names.
func mediaBootconfig(b []byte, codecs gfCodecSet) []byte {
	for _, h := range gfHostCodecs[:2] { // avcdec, hevcdec: the emulator's
		if codecs[h.typ] {
			b = withBootParam(b, "androidboot.qemu.hwcodec."+h.name, "2")
		}
	}
	names := codecs.names()
	if len(names) == 0 {
		names = []string{"none"}
	}
	return withBootParam(b, "androidboot.bacon.codecs", strings.Join(names, ","))
}
