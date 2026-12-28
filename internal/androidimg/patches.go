package androidimg

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

// minigbmPatches are what patchMinigbm changes in minigbm's dumb-buffer
// backend (vkms, bacon's screen) of Android 14 (libminigbm_gralloc.so of
// Cuttlefish 17174556), for the emulator's video decoders:
//
//   - NV12 buffers may be scanned out (COMPOSER_OVERLAY): Chrome asks for
//     its video frames so, and without it no video plays. bacon's composer
//     composes every layer with the GPU, so the flag is only a hint. One
//     instruction of dumb_driver_init's drv_modify_combination(NV12, ...)
//     gets BO_USE_SCANOUT: mov w3, #0x60c0 -> #0x60c1.
//   - The flexible YUV format (YCBCR_420_888) is YV12 for buffers that only
//     the CPU and a decoder use, as the emulator's gralloc has it, and stays
//     NV12 for those of the GPU, the display and cameras. The decoders copy
//     their frames into such a buffer plane by plane, without the layout's
//     column step: into NV12 V went over U, and apps that read the frames
//     got the wrong colours. drv_resolve_format_and_use_flags_helper is
//     written anew in its 128 bytes (testdata/minigbm-resolve.s, made with
//     llvm-mc -triple=aarch64).
//   - The rows of dumb buffers are not padded to 64 pixels: drv_dumb_bo_create_ex
//     rounds the width up (and w22, w8, #~63 -> mov w22, w22; the height is
//     still rounded), and a buffer 922 pixels wide had rows of 960. bacon's
//     kernel pads the rows itself as the host's GPU lays out a linear image
//     (64 bytes on Windows), and the guest's Venus gives gralloc's rows to
//     the host: a GPU without VK_EXT_image_drm_format_modifier (Windows)
//     takes only its own, and SystemUI aborted ("failed to do deferred
//     gralloc buffer bind").
var minigbmPatches = []struct {
	off      int
	old, new string // hex
	what     string
}{
	{0x12E28, "03188c52", "23188c52", "NV12 may be scanned out"},
	{0x12D00, "28278752610000b928e7a672820000f93f00086be0010054282787522827a7723f00086be0000054282787522807a7723f00086be10100545f047af2e0000054c8c98a522846a672680000b9c0035fd648f87f9206000014084b88524886a672680000b9880040f908f97192880000f9c0035fd6000000000000000000000000",
		"610000b92827875228e7a6723f00086ba0020054080d08523f00086b40010054080108523f00086b810100545f2040f2e100005442f8729228cb8a522846a672050000145f047af220010054c8c98a522846a672680000b9e80302aa880000f9c0035fd648f87f92fdffff1748f87192094b88524986a672690000b9f8ffff17",
		"YCBCR_420_888 is YV12 for the CPU"},
	{0x12414, "16651a12", "f603162a", "rows are not padded to 64 pixels"},
}

// x86_64's library has NV12's scan-out alone (the other two are arm64's
// code): in dumb_driver_init, mov ecx, 0x60c0; mov rdi, rbx; mov esi,
// 'NV12', with NV21's call (mov ecx, 0x4000; ...; mov esi, 'NV21') right
// after, gets 0x60c1. Before, the goldfish decoder crashed on the block it
// did not get.
var (
	minigbmNV12x86 = []byte{0xb9, 0xc0, 0x60, 0x00, 0x00, 0x48, 0x89, 0xdf, 0xbe, 0x4e, 0x56, 0x31, 0x32}
	minigbmNV21x86 = []byte{0xb9, 0x00, 0x40, 0x00, 0x00, 0x48, 0x89, 0xdf, 0xbe, 0x4e, 0x56, 0x32, 0x31}
)

// patchMinigbmX86 patches x86_64's library b, if it is the one expected.
func patchMinigbmX86(b []byte) ([]byte, []string, bool) {
	done := append([]byte{minigbmNV12x86[0], 0xc1}, minigbmNV12x86[2:]...)
	find := func(pat []byte) []int {
		var at []int
		for i := 0; ; {
			j := bytes.Index(b[i:], pat)
			if j < 0 {
				return at
			}
			i += j
			if end := min(len(b), i+len(pat)+64); bytes.Contains(b[i+len(pat):end], minigbmNV21x86) {
				at = append(at, i)
			}
			i++
		}
	}
	found, patched := find(minigbmNV12x86), find(done)
	switch {
	case len(found) == 1 && len(patched) == 0:
		b = bytes.Clone(b)
		b[found[0]+1] = 0xc1
		return b, []string{"minigbm: NV12 may be scanned out"}, true
	case len(patched) == 1 && len(found) == 0:
		return b, []string{"minigbm: patched already: NV12 may be scanned out"}, true
	}
	return b, nil, false
}

// minigbmRows are the instructions of Android 17's minigbm (the SDK's
// vendor, libminigbm_gralloc.so of 37.0_r08) that pad the rows of dumb
// buffers to 64 pixels, llvmpipe's tiles, as Android 14's did (above):
// virtio-gpu's backend without 3D (virgl_2d_dumb_bo_create, which takes the
// card that calls itself virtio_gpu for the emulator's composer) rounds the
// width up before drv_dumb_bo_create_ex, and drv_dumb_bo_create_ex does
// for the other dumb drivers (vkms). The rounding of the width becomes a
// move; the height is still rounded. A 600-pixel buffer had rows of 2560
// bytes, where the Adreno's linear image has 2432, and SurfaceFlinger
// aborted on its first texture ("Could not create EGL image"). Linux's AMD
// GPUs lay out rows of 256 bytes, which 64 pixels of 4 bytes always are.
// Each is found by its instructions and the rounding replaced, in arm64's
//
//	add w9, w22, #63; add w10, w23, #63; movk w11, #0x2020, lsl #16; and w9, w9, #~63 -> mov w9, w22
//	add w8, w22, #63; add w9, w24, #63; mov w0, w20; and w22, w8, #~63 -> mov w22, w22
//
// and in x86_64's
//
//	lea esi, [r13+63]; and esi, -64; lea edx, [r12+63]; ... -> mov esi, r13d; nop
//	add r12d, 63; and r12d, -64; add r13d, 63; ... -> nop
var minigbmRows = [][]struct {
	what, old, new string // hex
}{{
	{"virtio-gpu's dumb buffers: rows are not padded to 64 pixels",
		"c9fe0011eafe00110b04a47229651a12", "c9fe0011eafe00110b04a472e903162a"},
	{"dumb buffers: rows are not padded to 64 pixels",
		"c8fe001109ff0011e003142a16651a12", "c8fe001109ff0011e003142af603162a"},
}, {
	{"virtio-gpu's dumb buffers: rows are not padded to 64 pixels",
		"418d753f83e6c0418d54243f83e2c0817b1052382020", "4489ee0f1f4000418d54243f83e2c0817b1052382020"},
	{"dumb buffers: rows are not padded to 64 pixels",
		"4183c43f4183e4c04183c53f4183e5c0", "0f1f8400000000004183c53f4183e5c0"},
}}

// patchMinigbmRows patches Android 17's library b, if it has each patch of
// one of minigbmRows once, patched or not.
func patchMinigbmRows(b []byte) ([]byte, []string, bool) {
	type at struct {
		off  int
		done bool
	}
next:
	for _, set := range minigbmRows {
		var found []at
		for _, p := range set {
			old, _ := hex.DecodeString(p.old)
			nw, _ := hex.DecodeString(p.new)
			no, nn := bytes.Count(b, old), bytes.Count(b, nw)
			switch {
			case no == 1 && nn == 0:
				found = append(found, at{bytes.Index(b, old), false})
			case nn == 1 && no == 0:
				found = append(found, at{bytes.Index(b, nw), true})
			default:
				continue next
			}
		}
		b = bytes.Clone(b)
		var said []string
		for i, p := range set {
			if found[i].done {
				said = append(said, "minigbm: patched already: "+p.what)
				continue
			}
			nw, _ := hex.DecodeString(p.new)
			copy(b[found[i].off:], nw)
			said = append(said, "minigbm: "+p.what)
		}
		return b, said, true
	}
	return b, nil, false
}

// patchMinigbm patches the library b; one that is not the one expected is
// left alone (and said so).
func patchMinigbm(b []byte) ([]byte, []string, error) {
	// The instruction before the first loads NV12's fourcc into w20.
	if len(b) < 0x12E28 || binary.LittleEndian.Uint32(b[0x12E24:]) != 0x528AC9D4 {
		out, said, ok := patchMinigbmX86(b)
		if rows, more, found := patchMinigbmRows(out); found {
			out, said, ok = rows, append(said, more...), true
		}
		if ok {
			return out, said, nil
		}
		return b, []string{"minigbm: not the library expected; left alone"}, nil
	}
	b = bytes.Clone(b)
	var said []string
	for _, p := range minigbmPatches {
		old, _ := hex.DecodeString(p.old)
		nw, _ := hex.DecodeString(p.new)
		cur := b[p.off : p.off+len(old)]
		switch {
		case bytes.Equal(cur, nw):
			said = append(said, "minigbm: patched already: "+p.what)
		case bytes.Equal(cur, old):
			copy(cur, nw)
			said = append(said, "minigbm: "+p.what)
		default:
			return nil, nil, fmt.Errorf("minigbm: not the library expected at %#x", p.off)
		}
	}
	return b, said, nil
}

// The emulator's video decoders that bacon serves (c2.goldfish.*, on the
// host's hardware through /dev/goldfish_address_space) in the SDK image's
// media_codecs.xml files: H.264 and HEVC. VP8 and VP9 go (the host has no
// such decoder), and so do the OMX ones (there is no OMX service). HEVC is
// added to media_codecs_google_video.xml's <Decoders>: the SDK lists it
// outside of any <Decoders> in media_codecs.xml, where it is not read.
var droppedCodecs = []string{"c2.goldfish.vp8.decoder", "c2.goldfish.vp9.decoder", "OMX.android.goldfish.h264.decoder",
	"OMX.android.goldfish.vp8.decoder", "OMX.android.goldfish.vp9.decoder"}

const hevcCodec = `
        <MediaCodec name="c2.goldfish.hevc.decoder" type="video/hevc">
            <Limit name="size" min="96x96" max="4096x4096" />
            <Limit name="alignment" value="2x2" />
            <Limit name="block-size" value="16x16" />
            <Limit name="blocks-per-second" range="24-2073600" />
            <Limit name="bitrate" range="1-120000000" />
            <Limit name="frame-rate" range="1-480" />
            <Limit name="performance-point-3840x2160" value="30" />
            <Feature name="adaptive-playback" />
        </MediaCodec>`

var h264Codec = regexp.MustCompile(`(?s)<MediaCodec name="c2\.goldfish\.h264\.decoder".*?</MediaCodec>`)

// editCodecs is codecs.py for one of the two files.
func editCodecs(name, s string) string {
	for _, n := range droppedCodecs {
		re := regexp.MustCompile(`(?s)\s*<MediaCodec name="` + regexp.QuoteMeta(n) + `"[^>]*?(/>|>.*?</MediaCodec>)`)
		s = re.ReplaceAllString(s, "")
	}
	if name == "media_codecs_google_video.xml" && !strings.Contains(s, "c2.goldfish.hevc.decoder") {
		if loc := h264Codec.FindStringIndex(s); loc != nil {
			s = s[:loc[1]] + hevcCodec + s[loc[1]:]
		}
	}
	return s
}
