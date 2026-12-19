# GPU support (prototype)

`bacon run --gpus all IMAGE ...` lets CUDA programs use the host GPU. Nothing has to be installed in
the image: as with WSL2, the Linux user-mode libraries come from the Windows driver.

## How it works

```
CUDA program -> libcuda.so (WSL build) -> ioctl(/dev/dxg) -> bacon -> D3DKMT* (gdi32.dll) -> GPU driver
```

- `/dev/dxg` (`internal/kernel/dxg.go`) is the interface WSL2 exposes. Its ioctls mirror the D3DKMT
  functions and use the same structure layouts. bacon copies the structures, translates the pointers
  and calls the function. The private driver data inside is passed on untouched, so nothing here is
  specific to one GPU vendor.
- Memory shared with the driver is mapped into the guest as a *window*: host pages given guest
  physical addresses above RAM (`internal/vm/window.go`). This covers fences, which CUDA polls.
- When an allocation uses the program's own memory, the driver needs it contiguous in the host
  process. bacon moves that mapping into a contiguous host buffer and maps the buffer in its place.
- Mounted read-only: the files of `System32\lxss\lib` and `Program Files\WSL\lib` (libdxcore) together
  at `/usr/lib/wsl/lib`, and the driver store at `/usr/lib/wsl/drivers`, as in WSL2. The paths matter:
  Intel's runtime opens `/usr/lib/wsl/lib/libdxcore.so` by that name.
- Only hardware adapters are listed, from any vendor.

## Results

RTX 2060 Max-Q, driver 512.78 (CUDA 11.6), Windows 11 build 26300, x86-64. Results of every copy and
kernel were verified.

| `cuda_bench.py` | WSL2 | bacon |
|---|---|---|
| create context | 206 ms | 156 ms |
| pageable copy, up / down | 3.2 / 3.6 GB/s | 2.5 / 2.5 GB/s |
| pinned copy, up / down | 6.6 / 6.5 GB/s | 6.2 / 6.8 GB/s |
| compute kernel | 117 ms | 116 ms |
| launch + sync | 32 us | 45 us |

One run each. Also passed: `nvidia-smi`, 20 runs in a row, three processes in one container, three
containers at once. PyTorch 1.13.1+cu116 from pip, in `python:3.10-slim`, trains a small network
(300 steps in 7.4 s, loss 2.29 to 0.008) and its matrix product matches the CPU. GPU memory returned to 0 MiB after bacon was killed.

## Limits

- The guest CPU has AVX2 and FMA if the host has them, but no AVX-512 or AMX. The results above were
  measured before that, with SSE4.2 only.
- All processes of a container share one GPU address space, because the driver sees a single Windows
  process (bacon). Isolation between them, and forking after CUDA is initialised, need a helper process
  per guest process.
- A write by another thread while its memory is being moved to a contiguous buffer can be lost.
- The end of an allocation that uses program memory is unknown to bacon, so the whole rest of the
  mapping is moved.
- `bacon run` takes only `--gpus all`. The Docker API (`docker run --gpus`, compose's `gpus:` and
  `deploy.resources.reservations.devices`) takes any request with the `gpu` capability or the
  `nvidia` driver, and gives the container all GPUs: counts, device IDs and options are ignored.
- Not implemented: sync files, native fences, sharing with the host, process enumeration and the
  feature query. They are reported as unsupported.
- Opening shared resources (not fences) and most of the rarely used calls are untested.
- CUDA itself only runs on NVIDIA GPUs. ROCm and Intel's runtimes are untested; see below.
- `--gpus` gives the container direct access to the GPU driver. Use it for trusted images only.

## AMD

On the integrated GPU of a Ryzen 9 4900HS (1002:1636, Renoir, gfx90c) `dxg_generic.py` passes in bacon
and WSL2: device, queue, fences, blocking wait, and program memory mapped for the GPU. It uses no
vendor library, so it shows that bacon reaches AMD's driver, not that programs can compute on it.

ROCm was not tried there, because AMD does not support that GPU under WSL: `librocdxg` only knows
gfx11 and newer, the GPU is not in AMD's WSL support matrix, and the installed 2021 driver has no
Linux libraries. Testing ROCm needs an RDNA3 or newer GPU (RX 7000/9000, recent Ryzen).

## Intel

No Intel GPU was available. What was checked instead:

- Intel's runtime (`intel-opencl-icd` in `ubuntu:24.04`) starts in bacon, loads libdxcore and queries
  the adapters through `/dev/dxg`. It then stops, as neither GPU is Intel's.
- The D3DKMT functions in its source were compared with bacon's ioctls. Native fences are the known
  gap: the libdxcore installed here does not export them, but newer GPUs and drivers may want them.
- The driver store path, which it needs to find `libwsl_compute_helper.so` in the Windows driver, is
  the same in bacon and WSL2 for both GPUs here.

To test on an Intel GPU with a current driver: run `dxg_generic.py`, then
`bacon run --rm --gpus all ubuntu:24.04 sh -c "apt-get update; apt-get install -y intel-opencl-icd clinfo; clinfo -l"`.
Recent GPUs need a newer runtime than Ubuntu 24.04 ships.

## Tests

`testdata/gpu`: `dxg_generic.py` (any vendor), `cuda_basic.py`, `cuda_bench.py`, `torch_train.py`. `dxgtrace.c` is an `LD_PRELOAD`
logger that records the ioctls under WSL2 for comparison; `BACON_TRACE_DXG=1` prints bacon's.

## macOS: Vulkan

On macOS, `bacon run --gpus all IMAGE ...` gives Vulkan programs the Apple GPU. The image brings
Mesa (`mesa-vulkan-drivers` in Debian and Ubuntu, 25.0 or newer); bacon brings virglrenderer.

```
Vulkan program -> Mesa Venus (virtio_icd) -> ioctl(/dev/dri/renderD128) -> bacon
  -> virglrenderer -> virgl_render_server -> Vulkan loader -> MoltenVK -> Metal
```

- `/dev/dri/renderD128` (`internal/kernel/virtgpu.go`) implements the virtio-gpu DRM ioctls Venus
  uses. There is no virtio device: bacon passes the command streams straight to virglrenderer
  (`internal/virgl`, loaded with dlopen, so bacon builds without it). sysfs describes the node as a
  platform device, which is how libdrm finds it.
- Blob resources (the command ring, Vulkan memory that the host can see) are shared memory that
  virglrenderer maps into bacon. bacon maps them into the guest as windows (`internal/vm/window.go`).
  Their sizes are rounded up to the 16 KiB host page, and newer Mesa is told that alignment.
- There are no DRM syncobjs, so Mesa simulates them with the sync files that EXECBUFFER returns.
  bacon signals those from virglrenderer's fence callbacks.
- Each open of the node is one Venus context in virglrenderer's render server, which starts a
  worker process per context.

### Setup

The installer ships virglrenderer (Venus only), its render server and MoltenVK in
`/usr/local/bacon/lib` and `/usr/local/bacon/libexec`, so nothing else has to be installed:

```
bacon run --rm --gpus all debian:trixie-slim sh -c \
  'apt-get update && apt-get install -y mesa-vulkan-drivers vulkan-tools && vulkaninfo --summary'
```

With a bacon built from source, build them with the script the installer uses. It needs only the
Xcode command line tools: meson and ninja come from PyPI into a temporary venv, MoltenVK is the
prebuilt release (its digest is checked), and nothing is installed outside the prefix.

```
tools/darwin/build-virglrenderer.sh ~/bacon-virgl
export BACON_VIRGL_LIB=~/bacon-virgl/lib/libvirglrenderer.1.dylib   # or put lib/ and libexec/ beside bacon's bin/
```

bacon looks for the library in `$BACON_VIRGL_LIB`, in `lib/` beside the `bin/` directory of bacon
(through links such as `/usr/local/bin/bacon`), then in Homebrew's `lib`. The render server comes
from `../libexec` beside the library, or from `$RENDER_SERVER_EXEC_PATH`. It opens `libvulkan.dylib`,
`libvulkan.1.dylib`, then `libMoltenVK.dylib` by name, so bacon sets `DYLD_FALLBACK_LIBRARY_PATH` to
the library's directory, then Homebrew's `lib`, unless it is already set. Without a Vulkan loader it
uses MoltenVK directly. If Homebrew's `vulkan-loader` is installed, it is found first, and then needs
Homebrew's `molten-vk` too.

### Results

Apple M2, macOS 27.2, MoltenVK and Vulkan loader from Homebrew, `debian:trixie-slim` with Mesa
25.0.7. The guest sees `Virtio-GPU Venus (Apple M2)`, Vulkan 1.2.

`testdata/gpu/vk_compute.c` (4M invocations of 1000 LCG steps each, every result checked on the
CPU), two runs each:

| | MoltenVK on the host | Venus in bacon | llvmpipe in bacon |
|---|---|---|---|
| compute | 131-161 Gsteps/s | 130-155 Gsteps/s | 4.6 Gsteps/s |
| empty submit + wait | 18-21 us | 170 us | 42 us |

Work on the GPU runs as fast as on the host. Each submission costs about 150 us more.

With what the installer ships (virglrenderer 9dd17211, MoltenVK 1.4.2 used without a loader) on an
Apple M1, macOS 27.2, the same image sees `Virtio-GPU Venus (Apple M1)`, Vulkan 1.2, and
`vk_compute.c` passes at 135-148 Gsteps/s, 184 us per empty submit and wait.

llama.cpp `llama-bench` (build 06e5baa, Qwen2.5 0.5B Instruct Q4_K_M, `-ngl 99`), tokens/s:

| | Metal on the host | Vulkan (MoltenVK) on the host | Venus in bacon |
|---|---|---|---|
| pp512 | 2789 | 1613 | 1609 |
| tg128 | 146 | 56.7 | 56.8 |

In bacon, llama.cpp runs as fast as its Vulkan backend does natively on the host. That backend is
slower than its Metal one on Apple GPUs; the gap comes from MoltenVK, not from bacon.

### Limits

- Compute and offscreen rendering only. There is no display (no WSI surface or swapchain).
- Vulkan 1.2 and the features MoltenVK has. Mesa 25.0 or newer is needed in the image.
- Each submission costs about 150 us more than on the host (see above).
- Only Venus: no OpenGL (virgl), and no DRM syncobjs.
- Like `--gpus` on Windows, the container reaches the host's GPU driver through the render server.
  Use it for trusted images only.
