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
| Apple Silicon (macOS) | VideoToolbox | not tested in bacon; hwmediacodec was tested on an M3 |

The devices offer only the codecs that the host has in hardware. On Linux hosts
hwmediacodec uses VA-API, Intel's VPL or NVIDIA's libraries; a container with the device may load them and open
`/dev/dri` and `/dev/nvidia*`, but no codec has been tried there yet.

With several GPUs NVIDIA comes first. Set `HWMEDIACODEC_BACKENDS=mediafoundation` in the environment
of bacon (not of the container) to skip it.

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
