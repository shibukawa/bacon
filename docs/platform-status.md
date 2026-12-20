# Platform status

What bacon does on each system, from its code, and what has been tried on which machine. The
platforms page of the site (`website/content/docs/guide/platforms.mdx` and `.ja.mdx`) shows the
same for users; keep the two in step.

## For whoever verifies something

Agents and people trying bacon on a machine: try what is marked ⚠️ or "not tried" for that machine,
then in one commit

1. add a row to [Verified](#verified) (what, system, machine, how, result, date), and to
   [Not verified yet](#not-verified-yet) remove what you tried;
2. change the mark in [Features](#features) if the result changes it (✅ works, ⚠️ works with limits
   or not tried, ❌ missing), and the platforms page of the site (English and Japanese) the same way;
3. if a page of the site says otherwise (devices, local names, ...), fix it too.

Commit to the branch `docs/sync-impl` (pull request #49) while it is open, and to a new branch from
`main` after that. Say in the commit message on which machine it was tried.

## Features

From the code at 6da8966 (`*_windows.go`, `*_darwin.go`, `*_linux*.go`, `runtime.GOOS`).

| Feature | Windows x64 | Windows ARM64 | macOS arm64 | Linux x64 | Linux arm64 | Code |
|---|---|---|---|---|---|---|
| Hypervisor | WHP | WHP | Hypervisor.framework | KVM | ❌ none | `internal/vm/hv_*` |
| Without a hypervisor | ❌ WHP needed | stub (debug events) | stub; interp for some low-address ELF | systrap (default), ptrace | ptrace (default), interp | `internal/vm/stub_*`, `systrap_linux.go`, `sysemu_linux.go`, `interp_arm64.go` |
| Images | linux/amd64 | linux/arm64 | linux/arm64 | linux/amd64 | linux/arm64 | `vm_amd64.go`, `vm_arm64.go` |
| Engine API | named pipe | named pipe | Unix socket | Unix socket | Unix socket | `internal/apisock` |
| Refusing API connections from containers | ✅ | ✅ | ✅ | ✅ | ✅ | `internal/guestguard` |
| Confinement of container processes | ⚠️ partial: files stay reachable | ⚠️ same | ✅ Seatbelt | ✅ Landlock, seccomp | ✅ Landlock, seccomp | `internal/lockdown`, `internal/container/confine_*` |
| Shared page cache | ✅ | ✅ | ✅ | ✅ (also without KVM) | ✅ | `internal/pcache` |
| Bind mounts following host changes | ✅ | ✅ | ✅ | ✅ inotify | ✅ inotify | `internal/vfs/hostwatch_*` |
| fork, checkpoint | ✅ | ✅ | ✅ | ✅ | ✅ | `internal/container/fork_*` |
| `IMAGE@container` process names | ✅ `.exe` | ✅ `.exe` | ✅ | ✅ | ✅ | `internal/procname` |
| GPU: CUDA (`/dev/dxg`) | ⚠️ prototype | ⚠️ no CUDA on Adreno | ❌ | ❌ | ❌ | `internal/kernel/dxg_*` |
| GPU: Vulkan (Venus) | ⚠️ virglrenderer.dll in process | ⚠️ same | ⚠️ render server, MoltenVK; needs cgo | ⚠️ `bacon-gpu` and the host's virglrenderer: a real GPU works without KVM, not with it | ⚠️ same; not tried | `internal/virgl`, `cmd/bacon-gpu` |
| Sound (`/dev/snd`) | ✅ WASAPI | ✅ WASAPI | ✅ Core Audio (cgo); host loopback needs 14.2 | ⚠️ client of PulseAudio or PipeWire; `paplay`, `pacat` time out draining | ✅ same | `internal/audio`, `internal/pulse` |
| Video codecs (`/dev/video10`, `11`) | ✅ NVIDIA, Media Foundation | ✅ Media Foundation | ✅ VideoToolbox | ✅ VA-API (AMD tried); VPL, NVIDIA not tried | ⚠️ same; not tried | hwmediacodec `backends_*` |
| `.bacon.local` names | ✅ NRPT, 127.0.0.2 | ✅ | ✅ `/etc/resolver`, port 15353 | ⚠️ systemd-resolved 258+, ports 18080/18443 unless low ports are allowed | ⚠️ same | `internal/localnames/resolver_*` |
| HTTPS for the names (CA) | user store | user store | login keychain | system store (administrator), NSS with `certutil` | same | `internal/localnames/truststore_*` |
| Event log (`bacon install events`) | ✅ | ✅ | ❌ | ❌ | ❌ | `internal/winevent` |
| `bacon service install` | Run key (`baconw.exe`) | same | launch agent | `systemd --user` | same | `cmd/bacon/service_*` |
| `docker` as a name for bacon | `docker.exe` (bacon-alias) on the user's Path | same | `~/.local/bin/docker` | same | same | `cmd/bacon/docker.go`, `cmd/bacon-alias` |
| Tray app (`bacon-desktop`) | ✅ | ✅ | ✅ | ✅ GTK 4, WebKitGTK 6.0; GNOME needs AppIndicator | ✅ | `gui` |
| Installers | MSI | MSI | pkg, Homebrew | deb, rpm, Homebrew | deb, rpm, Homebrew | `packaging` |

## Without a hypervisor

| | With a hypervisor | Without one | Code, notes |
|---|---|---|---|
| Isolation | a VM per container | guest code is a host process, kept in by seccomp, ptrace, Seatbelt or the Windows sandbox | `docs/*-without-*.md` |
| System calls | an exit each: WHP about 8 µs, KVM 5–7 µs with IBPB, HVF about 2 µs; KVM answers simple ones in the guest | 0.6–2.5 µs | `internal/vm/fast_linux_amd64.go` |
| Starting programs, faults | fast | slower: a fault is a debug event (about 25 µs) or a Mach exception (9–16 µs) | |
| Guest memory outside RAM | ✅ | on Linux only the GPU's windows, which the stub maps itself (works on a Radeon); other such memory is "not supported without KVM" | `sewindow_linux.go`, `systrap_linux.go`, `sysemu_linux.go` |
| Low-address static programs on macOS | ✅ | translated, cached in `BACON_HOME/cache/xlate`; interp about 90 MIPS | `stub_xlate_darwin_arm64.go` |

## Verified

| What | System | Machine | How | Result | Date |
|---|---|---|---|---|---|
| Vulkan, real GPU, KVM | Linux x64 | AMD Ryzen AI 9 365, Radeon 880M (RADV), Ubuntu 26.10, Linux 7.3, virglrenderer 1.3.0 of Ubuntu | `vulkaninfo --summary`, `testdata/gpu/vk_compute.c` in `debian:trixie-slim` (Mesa 25.0.7), `VK_DEVICE=Radeon` | ❌ device listed, but `stuck in fence wait`; with `VN_PERF=no_fence_feedback` it ends with 34-42 % of the results wrong. Same with `BACON_LOCKDOWN=off`. See `docs/gpu.md` | 2026-12-20 |
| Vulkan, real GPU, systrap | Linux x64 | same | same, `BACON_BACKEND=systrap` | ✅ PASS, 270 Gsteps/s, 121 µs per empty submit + wait | 2026-12-20 |
| Vulkan, llvmpipe | Linux x64 | same | same, `VK_DEVICE=llvmpipe`, KVM and systrap | ✅ PASS, 6.6 and 7.4 Gsteps/s | 2026-12-20 |
| Video codecs (VA-API) | Linux x64 | same, `radeonsi` | `ffmpeg` with `h264_v4l2m2m`, `hevc_v4l2m2m`: 300 frames of 720p encoded and decoded, KVM | ✅ H.264 1.23 s / 0.81 s, HEVC 1.06 s / 0.85 s, about 45 dB PSNR | 2026-12-20 |
| Sound (PipeWire 1.4) | Linux x64 | same | `pactl info`, `ffmpeg -f pulse`, `parecord -d bacon_output.monitor`, `paplay`, `pacat`; without `--device /dev/snd` | ⚠️ all work but `paplay` and `pacat`, which fail after 30 s ("Failed to drain stream: Timeout"); refused without the device | 2026-12-20 |

## Not verified yet

- Windows x64: Vulkan (virglrenderer.dll) on a real GPU.
- macOS: video codecs with the stub backend; the shared page cache in the stub.
- Windows ARM64: the shared page cache in the stub.
- Linux x64: names and HTTPS (needs an administrator); the tray app (needs a desktop); Vulkan and video on
  Intel and NVIDIA GPUs; video codecs without KVM.
- Linux arm64: everything with a GPU, video or sound.
