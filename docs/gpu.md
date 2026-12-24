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
- On Windows on ARM64 (Adreno X2-45, driver 32.0.152.4) the device and the driver files are there, but
  `D3D12CreateDevice` fails with `DXGI_ERROR_UNSUPPORTED`, just as it does in WSL2 on that machine.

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
- `--gpus all` is the only form: whichever GPUs are asked for, the container gets all. It works through the
  Docker API too (the docker CLI, and `devices` with the capability `gpu` in a compose file).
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

The macOS installer and the Homebrew formula include virglrenderer, its render server and MoltenVK
(`lib/` and `libexec/` beside bacon's `bin/`), so there is nothing to set up:

```
bacon run --rm --gpus all IMAGE vulkaninfo --summary
```

Only a bacon built from source needs these steps. Fetch the release of
[bacon-contrib](https://github.com/shibukawa/bacon-contrib/tree/main/virglrenderer) that the installer
takes, checked against the SHA-256 in `tools/package/main.go`:

```
go run ./tools/package virglrenderer -out ~/bacon-virgl
export BACON_VIRGL_LIB=~/bacon-virgl/lib/libvirglrenderer.1.dylib   # or put lib/ and libexec/ beside bacon's bin/
bacon run --rm --gpus all IMAGE vulkaninfo --summary
```

To build it yourself, see `virglrenderer/build-macos.sh` in bacon-contrib. bacon calls it through
purego, so bacon itself needs no C compiler.

bacon looks for the library in `$BACON_VIRGL_LIB`, in `lib/` beside the `bin/` directory of bacon
(through links such as `/usr/local/bin/bacon`), then in Homebrew's `lib`. The render server comes
from `../libexec` beside the library, or from `$RENDER_SERVER_EXEC_PATH`. It opens `libvulkan` (the
Vulkan loader, or MoltenVK) by name, so bacon sets `DYLD_FALLBACK_LIBRARY_PATH` to the library's
directory, then Homebrew's `lib`, unless it is already set.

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

With virglrenderer 9dd17211 and MoltenVK 1.4.2 from bacon-contrib (MoltenVK used without a loader) on
an Apple M1, macOS 27.2, the same image sees `Virtio-GPU Venus (Apple M1)`, Vulkan 1.2, and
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

## Windows: Vulkan

Besides `/dev/dxg`, `--gpus all` gives containers on Windows the node `/dev/dri/renderD128`, for Vulkan
through Mesa's Venus driver as on macOS (see above for what the image needs). It works with any GPU
whose driver has Vulkan, also where `/dev/dxg` leads nowhere, as on the Adreno of Windows on ARM64.

```
Vulkan program -> Mesa Venus (virtio_icd) -> ioctl(/dev/dri/renderD128) -> bacon
  -> virglrenderer.dll -> vulkan-1.dll -> the GPU's driver
```

- The installer includes `virglrenderer.dll`, from
  [bacon-contrib](https://github.com/shibukawa/bacon-contrib), beside `bacon.exe`. For a bacon built
  from source, take it from the release there, or name it with `BACON_VIRGL_LIB`. Without it there is
  only `/dev/dxg`. `vulkan-1.dll` comes with Windows or the GPU's driver.
- There is no render server on Windows: the library and the driver run in the container's process
  (`internal/virgl/virgl_windows.go`), and are loaded when a program opens the node.
- The memory of a blob is what `vkMapMemory` gave, mapped into the guest with `WHvMapGpaRange`. A guest
  can have it freed while it is mapped. The library tells bacon just before
  (`virgl_renderer_set_blob_gone_callback`), which puts zeroed memory in its place
  (`PhysMem.DetachWindow`), so that the guest never sees what the driver or bacon has there next.
- It needs the Windows Hypervisor Platform, or the interpreter. The stub processes that run containers
  without it cannot map the driver's memory, so there the node is missing.
- Android containers with a screen get the node without `--gpus` (the label `bacon.gpu=off` turns it
  off), with a `virglrenderer.dll` that imports bacon's screen buffers, which are Vulkan memory on the
  GPU (`virgl_renderer_resource_import_win32`, bacon-contrib's `1001-windows-screen-buffers.patch`);
  see [android.md](android.md), step 6.

### Results

Adreno X2-45 (Snapdragon X2 Plus, driver 32.0.152.4), `debian:trixie-slim` with Mesa 25.0.7. The guest
sees `Virtio-GPU Venus (Qualcomm(R) Adreno(TM) X2-45 GPU)`, Vulkan 1.2, and the devices that Windows
has on top of Direct3D 12. Set `VK_DRIVER_FILES=/usr/share/vulkan/icd.d/virtio_icd.json` so that
Mesa's CPU renderer is not listed too. `vk_compute.c` finds every result right on the GPU, also four at a
time; four runs:

| | Adreno, Venus in bacon | Windows' CPU renderer, Venus in bacon |
|---|---|---|
| compute | 28-32 Gsteps/s | 4.6 Gsteps/s (one run) |
| empty submit + wait | 48-302 us | 32 us (one run) |

`testdata/gpu/vk_freed.c` (memory freed while a child process uses it), programs killed while the GPU
works for them, and killing the container pass. It was not measured on the host itself, and not tried
on x64.

### Limits

- Those of macOS: compute and offscreen rendering, only Vulkan, trusted images only.
- A driver that crashes takes the container with it, though not `bacon serve` or other containers.
- Work of a killed program stays on the GPU until it is done, and slows the others down until then.

## Linux: Vulkan

On Linux, `--gpus all` does what it does on macOS: the container gets `/dev/dri/renderD128` and
Vulkan through Mesa's Venus driver (see above for what the image needs). The host brings virglrenderer
and the Vulkan driver of its GPU.

```
Vulkan program -> Mesa Venus (virtio_icd) -> ioctl(/dev/dri/renderD128) -> bacon
  -> bacon-gpu -> virglrenderer -> virgl_render_server -> Vulkan loader -> the GPU's driver
```

- `bacon-gpu` is a small program of bacon's. It loads the libraries, so bacon does not, and a driver
  that crashes does not take the container with it. The container's process starts it when the
  container starts, as it may not start programs once it is confined, and talks to it over a socket
  (`internal/virgl`: `virgl_linux.go`, `wire`, `helper`).
- The memory of blob resources comes over that socket as file descriptors (shared memory or dma-bufs).
  bacon maps them, and the guest gets them as windows. With KVM that is a memory slot. Without it, a
  stub process receives the descriptor when the guest touches the memory, maps a piece of it and
  closes it (`internal/vm/sewindow_linux.go`). The command rings are in such memory, so the socket is
  not in the way of most of the work.
- The helper and what it starts are confined too (`internal/lockdown`): they reach the GPUs, the
  drivers and system information, not the user's files; they write no files and have no network.
  They see only the part of bacon's environment that drivers use. `BACON_LOCKDOWN` applies as it
  does to containers. Shader caches are off: one container must not prepare another's shaders.
- The helper ends with the container's process. Should it end before, Vulkan programs in the container
  fail, and the container must be removed and created again for a new one.

### Setup

| | |
|---|---|
| Debian, Ubuntu | `apt install libvirglrenderer1 virgl-server mesa-vulkan-drivers` (and `libgbm1`, for Android's screens) |
| Fedora | `dnf install virglrenderer mesa-vulkan-drivers` |
| Arch | `pacman -S virglrenderer` and the driver (`vulkan-radeon`, `vulkan-intel`...) |

virglrenderer must have been built with Venus and its render server, as Ubuntu 26.04's is. You must
be allowed to open `/dev/dri/renderD*` (at the desktop you are; otherwise join the group `render`).
bacon says at the start of the container what is missing.

`bacon-gpu` is looked for beside bacon and in `../lib/bacon`. For a bacon built from source:
`CGO_ENABLED=0 go build -o DIR/bacon-gpu ./cmd/bacon-gpu`, with `DIR` where bacon is.

- `BACON_GPU_HELPER`: another path of `bacon-gpu`.
- `BACON_VIRGL_LIB`: another `libvirglrenderer.so.1`. The render server is then taken from `libexec`
  beside its `lib`, if it is there, or from `$RENDER_SERVER_EXEC_PATH`.

`bacon serve` runs the containers, so it must have these variables, not only `bacon run`.

### Results

AMD Ryzen AI 9 365 with Radeon 880M (RADV), Ubuntu 26.10, Linux 7.3, virglrenderer 1.3.0 and
`virgl_render_server` of Ubuntu (unpacked, through `BACON_VIRGL_LIB` and `RENDER_SERVER_EXEC_PATH`),
`debian:trixie-slim` with Mesa 25.0.7 in the container. `vulkaninfo` lists
`Virtio-GPU Venus (AMD Radeon 880M Graphics (RADV STRIX1))` and `Virtio-GPU Venus (llvmpipe ...)`, with KVM
and without. `testdata/gpu/vk_compute.c`, one run each:

| | Radeon 880M | llvmpipe |
|---|---|---|
| KVM | PASS, 232-285 Gsteps/s, empty submit + wait 87-100 us | PASS, 6.8-7.1 Gsteps/s |
| systrap | PASS, 225-270 Gsteps/s, 94-121 us | PASS, 7.4-8.6 Gsteps/s |

The GPU writes much of the memory that it shares without the CPU's caches (write-combined). With KVM
on AMD the guest's page tables decide how the guest reads it, and bacon first made all of it
write-back: Venus waited for fence feedback that it never saw, and without feedback a third of the
results were wrong. bacon-gpu now passes on how virglrenderer says each resource is to be accessed
(`virgl_renderer_resource_get_map_info`), and the guest's entries for its pages get that type (PWT,
PCD, with the PAT of Linux, whose entry 1 is write-combining). Without KVM the stub maps the dma-buf
itself, so the host's type applies there anyway.

Before, on WSL2 on ARM64 without KVM (llvmpipe, Mesa 26.0.8, virglrenderer 1.2.0, six cores), with
`debian:trixie`:

| | llvmpipe on the host | Venus in bacon |
|---|---|---|
| compute | 1.2 Gsteps/s | 1.5 Gsteps/s |
| create, fill 16 MB, compile | 6 ms | 47 ms |
| empty submit + wait | 26 us | 82 us |

### Limits

- Those of macOS: compute and offscreen rendering, only Vulkan, trusted images only.
- Not tried: Intel and NVIDIA GPUs, arm64 hosts with a GPU.
- The GPU's driver must share its memory as dma-bufs that can be mapped (Mesa's drivers do).
  llvmpipe's memory is taken as the file it is when there is no `/dev/udmabuf`.
- A host with the musl C library (Alpine) cannot run `bacon-gpu`.
- Containers with a GPU cannot be forked or checkpointed.
