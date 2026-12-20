# Hardware video codecs

`bacon run --device /dev/video10 IMAGE ...` gives the container the H.264 and HEVC codecs of the GPU,
from any vendor. It works with the docker CLI too, through `bacon serve`.

```
bacon run --rm --device /dev/video10 -v C:\video:/v my-ffmpeg \
  ffmpeg -c:v h264_v4l2m2m -i /v/in.mp4 -c:v hevc_v4l2m2m -b:v 6M /v/out.mp4
```

## How it works

```
ffmpeg, GStreamer -> ioctl(/dev/video10, 11) -> bacon -> hwmediacodec -> NVDEC/NVENC, Media Foundation or VideoToolbox
```

The container sees a V4L2 memory-to-memory decoder (`/dev/video10`) and encoder (`/dev/video11`), the
interface and numbers of a Raspberry Pi. Either name in `--device` provides both. The host does the
work with [hwmediacodec](https://github.com/shibukawa/hwmediacodec), so the image needs no GPU driver
and the container gets no access to one.

| GPU | Used on the host | State |
|---|---|---|
| NVIDIA (x64) | NVDEC, NVENC | tested: RTX 2060 Max-Q |
| AMD | Media Foundation | tested: Radeon of a Ryzen 9 4900HS |
| Intel | Media Foundation | not tested in bacon |
| Qualcomm (ARM64) | Media Foundation | tested: Adreno X2-45 (H.264 both ways, HEVC encoder; that Windows offered no HEVC decoder) |
| Apple Silicon (macOS) | VideoToolbox | tested: M1 (below) |

The devices offer only the codecs that the host has in hardware. On Linux hosts
hwmediacodec uses VA-API, Intel's VPL or NVIDIA's libraries; a container with the device may load them and open
`/dev/dri` and `/dev/nvidia*`. On an AMD Radeon 880M (VA-API, `radeonsi`, Mesa of Ubuntu 26.10; KVM), the
devices offer H.264 and HEVC, and `ffmpeg` (`debian:trixie-slim`) with `h264_v4l2m2m` and `hevc_v4l2m2m`
encoded 300 frames of 720p `testsrc2` at 4 Mbit/s and decoded them again: H.264 in 1.23 s and 0.81 s, HEVC
in 1.06 s and 0.85 s, about 45 dB PSNR against the source (libx264 veryfast took 1.16 s, libx265 veryfast
5.40 s on the same CPU). Intel and NVIDIA on Linux have not been tried.

With several GPUs NVIDIA comes first. Set `HWMEDIACODEC_BACKENDS=mediafoundation` in the environment
of bacon (not of the container) to skip it.

On macOS (Apple Silicon) hwmediacodec uses VideoToolbox, with the hardware encoders and decoders
only. The device and its formats are the same as on Windows:

```
bacon run --rm --device /dev/video10 -v ~/video:/v my-ffmpeg \
  ffmpeg -c:v h264_v4l2m2m -i /v/in.mp4 -c:v hevc_v4l2m2m -b:v 6M /v/out.mp4
```

`--gpus all` (see [gpu.md](gpu.md)) is the other way to NVIDIA's codecs, for programs that use
CUDA, NVENC or NVDEC directly.

## Using it

- ffmpeg: `h264_v4l2m2m` and `hevc_v4l2m2m`, as decoder (before `-i`) and encoder. Set `-b:v`.
- GStreamer: `v4l2h264dec`, `v4l2h265dec`, `v4l2h264enc`, `v4l2h265enc`. Debian builds GStreamer for
  x86 without these elements; Alpine has them.

## Limits

- 8-bit 4:2:0 only (NV12 and YU12). No AV1, VP9 or 10-bit HEVC, no B-frames from the encoder.
- The encoder chooses the level itself. The level controls are accepted and have no effect.
- Every picture is copied between the GPU, bacon and the container.
- NVIDIA's driver limits the number of encoders open at once (3 with driver 512.78). Another one
  fails; it does not move to a second GPU.
- ffmpeg 5.1 hangs when the picture size changes in mid-stream: it waits for its own buffers.
  GStreamer handles the same stream.
- Only memory-mapped buffers: no DMABUF export, no user pointers, no media controller.

## Tested

1080p60 H.264 and HEVC on both GPUs above. Decoded frames are identical to ffmpeg's software decoder,
also with B-frames, after seeking and (GStreamer) across size changes.

macOS: Apple M1, macOS 27.2, Hypervisor.framework, `alpine:3.22` with ffmpeg 6.1 and GStreamer from
its packages. H.264 and HEVC both ways:

- ffmpeg encodes 600 frames of 1080p60 (`testsrc2`, from NV12 and from YU12) in about 3 s, every
  frame present, PSNR about 40 dB at 8 Mbit/s. Encoding 1, 30, 31, 150 and 600 frames gives as
  many frames.
- ffmpeg's decoder gives the same pictures as its software decoder for those streams, for a libx264
  stream with B-frames, and after seeking into it.
- GStreamer: `v4l2h264enc` and `v4l2h265enc` encode 300 frames of 720p; `v4l2h264dec` and
  `v4l2h265dec` decode them, and the 1080p stream above, to the same pictures as ffmpeg's software
  decoder.

macOS with the stub backend (`BACON_BACKEND=stub`, same M1, `alpine:3.22`, ffmpeg): 300 frames of 720p
`testsrc2`, H.264 and HEVC at 4 Mbit/s. Encoding takes 4.0 s and 3.8 s (Hypervisor.framework 0.9 s and
1.1 s), decoding 3.7 s and 3.6 s (0.6 s and 0.5 s); 300 frames each. The decoded pictures are byte for byte
those of ffmpeg's software decoder, PSNR 44.3 dB and 45.9 dB against the source.

Not tested on macOS: size changes in mid-stream.
