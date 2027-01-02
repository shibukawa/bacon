# Android

Android runs on bacon without a Linux kernel, the same way as containers. Android 17 (the SDK's
image with Google APIs) boots to the home screen on macOS (Apple Silicon), Windows on ARM64 and
Linux x64, on the host's GPU or on SwiftShader (Windows x64 not tried yet). What follows began as the plan; the
parts still to do are marked so, and [Found so far](#found-so-far) tells what it took.

## Quick start

```
bacon android run
```

That is all: it makes the image `android:17` if it is not there (`bacon android pull`: it downloads
the SDK's system image from Google, about 2 GB, after showing its license and asking for y), creates
the container `android` and opens its screen. Again later, it starts (or wakes) the same container;
its `/data` (apps installed, accounts, settings) stays in the container until `bacon rm`, and the
boots after the first take about half as long. The host's GPU, sound, cameras, location and video codecs
come without options; on macOS the installer (or Homebrew) brings what the GPU takes.

```
bacon android run -d                    # no viewer; bacon android view android opens it later
bacon android run --name pixel          # another container
bacon android run android:14            # Android 14 (android:17-x86_64 etc. for a processor)
bacon android run --accept-license      # without a terminal (CI): agree to the license unasked
```

Then `bacon android install --launch android app.apk`, `bacon android logcat -p PACKAGE android`, and
`bacon exec -it android /system/bin/sh` for a shell. On an M1 MacBook Air (macOS 27) the home screen
shows 72 s after the container starts, on the GPU (36 s when started again).

Android is a Linux userland. On bacon it would be what Waydroid is on a Linux host (Android in a
container on the host's kernel), with bacon as the kernel. The VM, the stubs and the system call
handling stay as they are. Android forks Zygote for every app, which suits bacon's fork and
copy-on-write. Images: arm64 on Apple Silicon and Windows on ARM64, x86_64 on Linux and Windows x64.

## Commands

Done (`bacon android` lists them):

```
bacon android run [-d] [--name NAME] [--accept-license] [IMAGE]
bacon android view CONTAINER
bacon android pull [--accept-license] [14]
bacon android install [--launch] CONTAINER APK...
bacon android launch CONTAINER PACKAGE
bacon android logcat [-p PACKAGE] CONTAINER [LOGCAT ARGS...]
bacon android key CONTAINER KEY...          # power, volume-up, volume-down, back, home, overview; --long
bacon android rotate CONTAINER left|right|0|90|180|270
bacon android location CONTAINER [host | LATITUDE LONGITUDE [ALTITUDE]]
```

Planned:

```
bacon android run ... [--browser] [--headless] [--size 1080x2400] [--dpi 420]
bacon android view CONTAINER --browser
bacon android shell CONTAINER [CMD...]      # for now: bacon exec -it CONTAINER /system/bin/sh
bacon android push|pull CONTAINER SRC DST
bacon android ls | stop | rm                # for now: bacon ps, stop, rm
bacon android adb CONTAINER [ARGS...]      # the SDK's adb -s emulator-N ARGS (shell without)
```

- `run` starts the emulator as a container of `bacon serve` and opens the viewer
  (`bacon android view`). Without IMAGE it is `android:17`, of the host's processor. It makes the
  image first if it is not there (`bacon android pull`, which shows the SDK image's license and asks
  for y; without a terminal it stops and says to use `--accept-license`), creates the container
  (`android`, or `--name`) or starts (unpauses) the one there is, waits for its screen, prints what
  the device has of the host's devices and opens the screen; `-d` opens none, and `view` opens it
  later. `bacon run android:17` (or `android:14`) also makes the image if it is missing (the older
  names, `android:34`, are taken for `android:14`), and `bacon run android` (Docker Hub has no
  `library/android`: it answered 401) says what to do instead. `bacon run` is the way to give the
  container labels (`bacon run -d --name android -l bacon.gpu=off android:17`). Closing the
  window puts it to sleep (see Decisions). Planned: `--headless` (CI).
- `--browser` shows the screen in the browser instead of the viewer (see below).
- `shell`, `install`, `push`, `pull` and `logcat` need neither adb nor adbd: bacon is the kernel.
  `install` runs `pm install -S SIZE` with the APK on its standard input, `logcat` runs `logcat`;
  `shell` will be `bacon exec CONTAINER /system/bin/sh`, `push` and `pull` will copy through the
  file system as `bacon cp` does.
- adbd's port 5555 is published on localhost, on the ports of the SDK's emulators, so that the adb
  of the SDK finds it by itself (Android Studio, Gradle's `connectedCheck`, scrcpy): see adb below.
  `bacon android adb` runs that adb with `-s emulator-N`.
- Images: see below. Without IMAGE, a default image for the host's architecture.
- The app (`gui/`, Wails) only launches: Android containers appear in the monitor, and "Open screen"
  starts `bacon android view`. It shows no screen itself.

## Images

The SDK's emulator gets its images with `sdkmanager "system-images;android-35;google_apis;arm64-v8a"`:
API level, variant (`default`, `google_apis`, `google_apis_playstore`) and ABI. The repository's XML
(`dl.google.com/android/repository/sys-img/...`) lists zip files with `system.img`, `vendor.img`,
`ramdisk.img`, `userdata.img`, `kernel-ranchu` and `build.prop`. Newer API levels may have dynamic
partitions (super) and EROFS; to be checked.

bacon keeps them as images in its store (`internal/image`):

```
bacon android pull                           # android:17, the host's processor
bacon android pull 14                        # android:14
bacon android run android:14 --name old      # pulls first if needed
bacon images                                 # they are listed with the others
bacon rmi android:14
```

- Names are `android:VERSION` and `android:VERSION-ARCH` (`android:17-arm64`, `android:17-x86_64`),
  the Android version, Google APIs only. Planned: other variants, `bacon android images` and `rmi`.
  They are ordinary images: `bacon images` lists them, `rmi` and disk usage work as for others.
- Pulling happens on the user's machine: the XML, the zip, its sha1, then the partitions unpacked into
  layers (`internal/layerfile`). New: read-only ext4 and EROFS readers in Go, super partitions (as
  lpunpack), sparse images.
- Not used: `kernel-ranchu` (bacon is the kernel) and the first-stage init of the ramdisk. bacon mounts
  the partitions and starts second-stage init, as Waydroid does.
- User data (`userdata`) is the container's writable layer, or a named volume
  (`bacon run -v NAME:/data android:17`): what an AVD is to the SDK's emulator. It survives `stop`
  and `start`, `rm` resets it (a volume outlives the container). The image's fstab (`fstab.bacon`)
  still mounts `/data` as a tmpfs, as there are no block devices; bacon's kernel makes that mount
  the directory that is there (`androidData` in `kernel/mounts.go`), with the tmpfs's mode and
  owner, so images made before need no new pull. Its files are the host's, not bacon's memory. On
  an M1 Air the first boot takes 53 s, the next 22 s. Checkpoints would be snapshots.
- Compressed system apps: Chrome, WebView and Trichrome are stubs (`X-Stub/X-Stub.apk`) with the
  app as `X/X.apk.gz`, which PackageManager decompresses into `/data/app` on the first boot: 560 MB
  for Android 17, which were in bacon's memory while `/data` was a tmpfs. The pull puts the APKs in
  their place and drops the stubs (`decompressStubApps`): the image is 220 MB larger, the apps are
  system apps, and their native libraries, stored page-aligned in the APKs, load from there.
- License: the `google_apis` and `playstore` images come with the Android SDK's license, which
  presumably forbids passing them on. So bacon does not serve converted copies; each user pulls from
  Google after agreeing to the license once (as `sdkmanager --licenses`).
- Images built from AOSP (Cuttlefish's CI builds, for example) can be OCI images in a registry:
  `bacon android run ghcr.io/.../aosp:15` pulls as for containers.

Which to start with: the SDK's images are what users know, with Google Play, but expect goldfish's
devices (goldfish pipe, gfxstream). Cuttlefish's use virtio-gpu and drm_hwcomposer, closer to the KMS
above. To decide in step 1, from what the images contain.

## What the kernel has to add

| | |
|---|---|
| binder | `/dev/binder`, `hwbinder`, `vndbinder`, binderfs. Transactions, nodes and handles with their reference counts, death notifications, file descriptors passed along, the receive buffer mapped by the receiver (bacon writes into it directly). The largest part. |
| ashmem, memfd | Recent Android uses memfd. |
| KMS | `/dev/dri/card0`: one CRTC, one plane, dumb buffers, atomic commit and page flip events, for drm_hwcomposer. Done (step 3). |
| dma-buf, sync files | gralloc buffers passed between processes as file descriptors: PRIME export and import in `virtgpu.go`. |
| evdev | `/dev/input/event*`: a multi-touch panel and a keyboard. Done (step 3), fed by the viewer. |
| init | Its mounts, uevent netlink, cgroups for task profiles. The property service is user space. |
| VINTF | The kernel version and `/proc/config.gz` that Android checks. |

Risks:

- SELinux: Android's programs need to find it, even permissive (servicemanager stops without
  selinuxfs). bacon has a permissive one; see below. An enforcing image (user build, Google Play)
  would need SELinux itself.
- eBPF: bpfloader and netd expect `bpf()` since Android 12. To find out: stubs, or a changed image.
- Page size: the macOS host has 16 KiB pages, most apps expect 4 KiB.
- Windows: GLES and Vulkan go to the host's GPU through Venus, as on macOS (step 6), not through
  `/dev/dxg`, which leads nowhere on the Adreno of Windows on ARM64.

## The screen

No pixels are copied between processes. Scanout buffers are host memory mapped into the guest as
windows (`internal/vm/window.go`), backed by an object that can be shared, and the viewer maps the
same memory.

```
Android (SurfaceFlinger -> drm_hwcomposer)
  -> atomic commit -> bacon: KMS (internal/kernel/kms.go)
     -> "show buffer 3" -> viewer: puts the shared buffer on its window
     <- "frame 17 shown" <- viewer
  <- page flip event, at the next vblank after the viewers showed the frame
input: viewer -> "touch at x, y" -> evdev (internal/kernel/evdev.go)
```

`internal/screen` is between the two: a `Server` per screen, which the kernel shows frames on, and
the `Client` and window of a viewer. Vblanks come from a clock of the mode's refresh rate in the
kernel, not from the viewer: a screen that nobody looks at (or `--headless`) runs at the same pace.
A flip completes at the first vblank after every viewer has said that its frame is on the window, so
a buffer is free again, as in Linux, once the flip that replaced it is done. A viewer that does not
answer within 100 ms is not waited for.

The viewer is native on each OS, without cgo (purego, as for the rest of bacon), part of the bacon
binary. It only puts buffers on the screen and reads input.

| | Window | Shown with | Shared |
|---|---|---|---|
| macOS | NSWindow, layer-backed NSView | `layer.contents = IOSurface`, no copy | each dumb buffer is an IOSurface; its Mach port goes to the viewer, which finds the screen as a service in the login's bootstrap namespace (`bootstrap_check_in`, named after the container's ID) |
| Windows | HWND, the screen a child window | Vulkan swapchain; a GPU copy per frame into a texture, from the buffer's memory (GPU memory, or the section where the GPU has `VK_EXT_external_memory_host`), else through a staging buffer | each dumb buffer is a section, or with the GPU Vulkan memory exported as a Win32 handle; the viewer finds the screen as a named pipe (named after the container's ID) and duplicates each section's handle from the screen's process, which is confined and cannot open the viewer's |
| Linux | X11 window through xcb (Xwayland on Wayland) | Vulkan: the GPU copies the buffer into a texture, imported as a dma-buf (`VK_EXT_external_memory_dma_buf`: the GPU's buffers of containers with the GPU) or as host memory (`VK_EXT_external_memory_host`), else through a staging buffer (amdgpu imports no shared memory) | each dumb buffer is a memfd, or with the GPU a dma-buf of GBM; it goes over SCM_RIGHTS on a Unix socket of the abstract namespace named after the container's ID, either side checking that the other is the same user |

Rendering:

1. CPU (SwiftShader into dumb buffers). First: booting needs it anyway.
2. GPU. macOS: Venus -> MoltenVK, exported as IOSurface (`VK_EXT_metal_objects`) from the render
   server. Windows: Venus -> virglrenderer -> the GPU's Vulkan driver, into dumb buffers that are
   Vulkan memory of the host's GPU (`VK_KHR_external_memory_win32`).

### Browser

`--browser` serves the screen over WebRTC at `/android/NAME` of the monitor's server (`bacon ui`) and
opens it. hwmediacodec has what it takes: `capture.Recorder` encodes any `Source` (`Bounds`,
`ReadPixels`), `net/webrtc` streams it (pion, signalling by one HTTP POST, keyframe on joining and on
picture loss, about 100 ms of latency). bacon's `Source` reads the scanout buffer at each page flip.
Input comes back over a data channel into the same evdev.

- Needs a hwmediacodec release with `net/webrtc` (bacon uses v0.6.0).
- Later: native surfaces (IOSurface, D3D11 textures) as encoder input, so that the GPU path needs
  no copy for the browser either.

## Decisions

- Google Play after `google_apis`. `google_apis_playstore` images are user builds, enforcing: they
  boot on bacon's selinuxfs, which takes `enforce` and loads no policy (see Google Play below).
- The app only launches.
- Closing the window puts the emulator to sleep rather than stopping it, as Android takes long to
  boot: the screen goes off (the power key, through evdev), then the container is paused
  (`Kernel.Pause`: no CPU, memory kept). `run` or `view` wakes it (unpause, power key); `bacon
  android stop` ends it. A sleeping emulator does not survive bacon serve or the host: a container
  with a screen cannot be checkpointed. Done (`cmd/bacon/android_sleep.go`): see Sleep below.
- The Docker API does not show Android containers: not in `docker ps`, not in compose. `bacon
  android` and the monitor (with the app's "Open screen") do. Not yet: for now they are containers
  as others, in `bacon ps` too.
- Android 14 (API 34) and newer only. That settles ashmem or memfd, eBPF and ART's userfaultfd for
  the versions that matter, without the compatibility of older ones.
- macOS on Apple Silicon (arm64 images) first, with the macOS viewer. Windows x64 later: its images
  are x86_64, and apps for ARM need the native bridge there.
- Emulator features: rotation and clipboard first. Later, as needed: resizing, dropping APKs,
  location, sensors, camera, telephony.

## Open questions

Proposals in parentheses.

- The SDK emulator's network: `10.0.2.2` is the host (keep it, developers rely on it).
- Security: separation between apps rests on bacon's users, permissions and seccomp (say it is a
  development tool, not a sandbox for untrusted apps).
- Screen size and density: fixed at `run` or following the window (fixed first).

## Steps

1. Bionic binaries (`toybox`, `servicemanager`) from a system image, run with `bacon run`. Done.
2. binder. Done for the driver (`testdata/binder`); `service list` waits for step 5.
3. KMS with dumb buffers in windows; a test program in `testdata` that draws and flips. Done
   (`testdata/kms`, with evdev).
4. The viewer protocol and the macOS viewer (IOSurface, CALayer, input). Done (`internal/screen`,
   `bacon android view`).
5. Boot with SwiftShader to `sys.boot_completed`; adbd, `bacon android` commands. Done: the boot
   (Android 14, then 17, 16), `run`, `pull`, `install`, `launch`, `logcat`, `key`, `rotate`,
   `location`, adbd and `adb`.
6. `--browser`. To do.
7. The Windows viewer, then Linux. Both done (`internal/screen/view_windows.go`, `view_linux.go`).
8. GPU rendering, macOS first. Done (Venus on macOS, Windows and Linux).
9. Audio (tinyalsa, `/dev/snd`). Done.

## Found so far

Android 14, `google_apis` arm64 (`arm64-v8a-34_r14.zip`), on an M3.

- The image: `system.img` is a GPT disk with `vbmeta` and `super`; `super` holds system,
  system_ext and product (dynamic partitions); `vendor.img` holds vendor. All ext4, except
  system_dlkm (EROFS, not needed). `bacon android pull` makes a bacon image of them.
- APEXes hold nearly all libraries, the linker and ART. Most of Google's are compressed (the APEX is
  `original_apex` inside), their payloads EROFS or ext4. Unpacked to `/apex/NAME` with an
  `apex-info-list.xml`, as apexd would mount them; linkerconfig and derive_classpath read that.
- Bionic tags the pointers of its heap in the top byte, which the MMU of arm64 ignores (TBI) and
  Linux always lets it. bacon now does too (`mm.Untag`, TCR_EL1.TBI0); before, every program crashed
  in its first `malloc`.
- With that, `sh`, `toybox` and the rest run. Programs that init starts at boot (linkerconfig,
  derive_classpath) stop without system properties: they are init's (the property service and
  `/dev/__properties__`), so they come with step 5.
- binder (`internal/kernel/binder.go`, with `--device /dev/binder`): `testdata/binder` passes
  objects and handles, files, a nested call, one-way calls in order, a death notification and a call
  to the dead, across three processes.
- servicemanager starts on it once selinuxfs is there, loads the service contexts and serves. Its
  clients (`service`, `dumpsys`) wait for the property `servicemanager.ready`, which it cannot set
  without the property service: step 5 again.
- SELinux (`internal/kernel/selinux.go`), permissive, with binder: `/sys/fs/selinux` (its magic
  number, `enforce`, the status page, `access` allowing all, `load` taking a policy and dropping
  it), `/proc/PID/attr` with the labels of processes (exec takes `attr/exec`). Classes are unknown
  and therefore allowed (`deny_unknown` 0). Binder gives a manager that asks for it the context
  `u:r:su:s0`.
- Debugging: `bacon run --in-process` takes the environment (`BACON_TRACE_BINDER=1` prints
  commands and returns); `--strace` shows paths. Android logs to logd, or `/dev/kmsg` without it: a
  host file linked there shows `LOG(FATAL)` messages.

- KMS (`internal/kernel/kms.go`, with `--device /dev/dri/card0`; `/dev/input` comes along):
  one CRTC, encoder, connector (virtual, one mode) and primary plane, which takes XRGB8888,
  ARGB8888, XBGR8888 and ABGR8888 and covers the whole screen. Dumb buffers (pitch aligned to 256
  bytes), ADDFB/ADDFB2 (linear only), SETCRTC, PAGE_FLIP, SETPLANE, atomic commits (TEST_ONLY,
  NONBLOCK, ALLOW_MODESET, flip events, IN_FENCE_FD and OUT_FENCE_PTR as sync files), WAIT_VBLANK
  and vblank events, PRIME export and import of dumb buffers. The driver calls itself `bacon`; if
  gralloc (minigbm) wants a name it knows for dumb buffers (`vkms`?), that is for step 5. The
  default screen is 1080x2400 at 420 dpi, 60 Hz. The label `bacon.screen` sets another when the
  container is created (`-l bacon.screen=720x1600`, or `720x1600@320` with the density of the
  panel too); `bacon android run --size` will set it. Under SwiftShader the cost goes with the
  pixels: 720x1600 is 44% of them. Android's density (`ro.sf.lcd_density`, 320 in the image)
  stays, so 720 pixels are 360 dp, a phone's width.
- Dumb buffers need host windows: not with the stub backend (no hypervisor). On Linux they
  are memfds (the GPU's own buffers with the GPU), which the Linux viewer shows. A container with a screen cannot be
  checkpointed or forked, as with the GPU.
- evdev (`internal/kernel/evdev.go`): `event0` is a touch panel (multi-touch protocol B, one
  slot used, `INPUT_PROP_DIRECT`), `event1` a keyboard; each open has its own queue, timestamps
  follow `EVIOCSCLOCKID`. The viewer's mouse is a finger, its keys Linux key codes.
- The viewer (`bacon android view CONTAINER`, `internal/screen/view_darwin.go`): AppKit through
  purego, the window at the screen's aspect ratio. The layer shows the frame's IOSurface; a Core
  Image color matrix on it swaps R and B for RGBA buffers (Android's) and makes it opaque, as a
  display ignores the X of XRGB. Closing the window ends the viewer, not the container. `TestView`
  (with `BACON_TEST_VIEWER=1`) opens the window, clicks and types into it, and takes a picture of it
  to check the colors, which macOS only allows while the display is on and the session unlocked.
- The viewer of Windows (`internal/screen/view_windows.go`, `vulkan_windows.go`, the transport in
  `pipe_windows.go`): Win32 and Vulkan (`vulkan-1.dll`) through system calls, no cgo. Each dumb
  buffer is a section; the screen serves a named pipe that only the user's processes can open, and
  not other containers' (`lockdown.PipeSecurity`: the container's process must also be let in, to
  make the pipe's instances under its restricted token). The viewer maps each section read-only.
  Each frame is copied into a texture of its size (its image view puts R and B in their place and
  makes it opaque), which a quad draws into the swapchain's image, its corners turned with the
  device (`shaders/screen.{vert,frag}`, compiled to SPIR-V by glslang). The screen sits in the
  window at its aspect (black bars when the window has another: maximized, snapped), the toolbar
  on its right. Input: the mouse is a finger, and so is each finger of a touch screen (WM_POINTER);
  the wheel and two fingers on a touchpad drag a finger, which lifts once they stop; a touchpad's
  pinch (Windows sends it as Ctrl and the wheel) or Ctrl and the wheel pinch two fingers around the
  pointer; the mouse's side buttons are Back and Forward; keys go as Linux's codes from their scan
  codes, without the IME. The Device menu and the toolbar have the emulator's shortcuts on
  Windows: Ctrl+P (power), Ctrl+= and Ctrl+- (volume), Ctrl+Backspace (back), Ctrl+H (home),
  Ctrl+O (overview), Ctrl+Left and Ctrl+Right (rotate). `TestView` (with `BACON_TEST_VIEWER=1`)
  reads back the image that the viewer presents (the desktop has none while the session is
  locked); `TestConfinedScreen` serves a screen from a confined process.
- Debugging: `BACON_TRACE_KMS=1` prints the DRM ioctls. `/kms -demo` of `testdata/kms` (built for
  Linux) draws until it is stopped, for looking at the viewer.

### Step 5 so far

With `--device /dev/binder --privileged`, `init selinux_setup` as the command (after making
`/dev/socket`), Android 14's init boots without rebooting: logd, servicemanager, hwservicemanager,
vold, keystore2, apexd (flattened APEXes), bpfloader, credstore and the HALs start; `bacon exec NAME
logcat` reads the log, tombstones included. What it took, besides binder and SELinux:

- SELinux from the image's policy (CIL): classes, permissions, domain transitions at exec and for
  `create` (typetransition, else `X_exec` to `X`); labels from the image (`internal/androidfs` reads
  them, layers store them as xattrs), else from file_contexts; `SO_PEERSEC`.
- bpf(2) without running programs (`internal/kernel/bpf.go`): maps, pins in bpffs, programs and
  BTF taken, attachments noted. bpfloader loads all of the system's objects.
- `/dev/kmsg`, `/dev/ashmem`, `/proc/pressure`, reboot(2) ending the container, bind mounts and a
  shared mount namespace, the sysctls init.rc writes, the uevent socket.
- mremap of a range that mprotect had split into several VMAs (bionic's atexit array).

It stops at graphics. SurfaceFlinger finds no GLES implementation: this image has only the
emulator's (`libEGL_emulation`, over the goldfish pipe to gfxstream on the host) and ANGLE on
`vulkan.ranchu` (gfxstream too); gralloc and the composer are ranchu's (goldfish address space and
pipe). The sensors HAL wants the pipe as well. No SwiftShader, minigbm or drm_hwcomposer.

### Step 5: SDK's system on Cuttlefish's vendor

The SDK image's graphics need goldfish devices, so its system, system_ext and product (Google
APIs) run on the vendor and odm of Cuttlefish's Android 14 build (`aosp-android14-gsi`,
`aosp_cf_arm64_phone-userdebug`, from ci.android.com), whose graphics run in the guest: ANGLE on
SwiftShader, minigbm, composer3 on DRM. `bacon android pull` (`internal/androidimg`) takes
Cuttlefish's partitions out of its sparse `super.img` (EROFS), makes them 64-bit only, adds
`/bootconfig` (`androidboot.*`: graphics, `fstab_suffix=bacon`) and an fstab that mounts `/data` as
tmpfs (which the kernel makes the directory that is there: see Images). It downloads both zips
(pinned by SHA-256; the SDK's once its license is agreed to) and makes the image in about 50 s:

    bacon android run       # makes android:17 (asks about the license), starts and shows it

or step by step:

    bacon android pull      # android:17 (and android:17-ARCH; `pull 14` for Android 14); --accept-license agrees unasked
    bacon run -d --name android android:17
    bacon android view android

The pull shows the license that the SDK's repository (`sys-img2-4.xml`) names for the image, as
sdkmanager does (x86_64's is `android-sdk-license`, arm64's `android-sdk-arm-dbt-license`), and
asks; the agreement is kept by the license's ID and the SHA-256 of its text, so that a new text is
asked about again. Without a terminal it says to use `--accept-license`.

Nothing else is to be asked for. A container of an image that the pull made (its label
`io.github.shibukawa.bacon.android`, or Android's environment for older ones) gets binder and
root's privileges (init needs both, `Spec.AndroidImage`), and with binder what a phone has
(`Spec.AndroidDevices`, below): the screen and its touch panel, the GPU, sound (with the
microphone if the host has one), the host's cameras and its location; the sensors come with
Android. Its command is init (`androidimg.InitCmd`). Labels turn parts off: `bacon.gpu=off`,
`bacon.screen=off`, `bacon.sound=off`, `bacon.camera=off`, `bacon.location=off`. A pull removes what earlier pulls left: the
Android images that lost their name to it (unless a container uses them), and the downloads that
no release needs any more (the SDK's and Cuttlefish's zips of both processors stay).

With `--device /dev/binder --device /dev/dri/card0 --privileged`, the boot animation shows (Google's,
from SDK's product), drawn by SwiftShader through bacon's KMS. What it took on top: the KMS driver
named `vkms` (minigbm's dumb-buffer backend), `lseek` on dma-bufs, `/proc/bootconfig`, the names
of programs and files as reached (bind mounts of APEXes: the linker picks namespaces by them),
APEXes' shared libraries (`/apex/sharedlibs`) linked to where flattened apexd mounts them, and
bpf(2) privileges as Linux 6 checks them (netd uses pins, attaches with CAP_NET_ADMIN).

It boots to the home screen (Pixel launcher), `sys.boot_completed` about 50 s after init starts,
on an M3. What it took on top:

- netd's iptables rules: netfilter (`IPT_SO_*`), holding tables without filtering, as bpf(2) holds
  maps without running programs; cgroups that hold processes (`cgroup.procs`, `cgroup.kill`);
  `AF_KEY` sockets.
- keystore2's KeyMint: Cuttlefish's (and its gatekeeper, oemlock) talk to its host through
  `/dev/hvc*`, so the SDK vendor's software ones take their place, and its 64-bit audio HAL that of
  Cuttlefish (32-bit). No boot HAL: there is no misc partition, and vold waited for it.
- binder as Linux has it in what libbinder relies on: a thread decides once per read whether it
  takes the process's work (else a call to the process follows the completion of a one-way call,
  and libbinder runs it inside its next call); transactions in flight and unacknowledged
  ACQUIRE/INCREFS keep nodes.
- A descriptor table per thread made without `CLONE_FILES` (debuggerd's pseudothread closes all
  of its own); `POLLHUP` from a Unix socket whose peer closed (lmkd); DMA-BUF heaps (Codec2).
- Mount namespaces of their own for what unshares `CLONE_NEWNS` other than init (zygote's
  children: `vfs.Mounts`, over the mounts of all), for what zygote mounts over `/data/data`,
  `/data/user` and `/storage` for one app. Zygote's isolation of app data is still off (properties):
  it would bind each app's own directory from `/data_mirror`.
- A network: Ethernet on eth0, as Android's EthernetService finds it. rtnetlink keeps interfaces,
  addresses, routes and rules as netd and IpClient set them, and tells the sockets that listen
  (`internal/kernel/rtnl.go`); `/sys/class/net`, the interfaces' sysctls and the `SIOCSIF*` ioctls go
  with it. IpClient asks DHCP over a packet socket, and the kernel answers (`dhcp.go`) with the
  container's address for ever, the gateway as router and as DNS server, whose queries it forwards
  as those to 127.0.0.11. NetworkMonitor validates the network; apps reach the host's network
  through their sockets as other containers do; `ping` goes through the host as theirs.
- No Wi-Fi chip and no Bluetooth: Cuttlefish's come from its host (virtual wlan0, `/dev/hvc5`,
  nlinterceptor), so their HALs go, and the Bluetooth feature. Wi-Fi stays a feature (Google's apps
  take `WifiManager` for granted); wificond runs on generic netlink (nlctrl), which has no nl80211.
- No modem: Cuttlefish's RIL talks to a modem simulator on its host, and without one it never
  serves the radio HALs that its manifest declares. com.android.phone waited for them at every boot
  (`waitForDeclaredService` in `RIL.getRadioServiceProxy`), was killed for an ANR and started again,
  and once system_server's watchdog killed it as well. The pull drops the RIL, its manifest and the
  telephony features: Android runs as a tablet without a modem.
- No device lock: DeviceLockService is an APEX system service, which system_server finds in the
  `AndroidManifest.xml` of the APEX file, and with flattened APEXes PackageManager knows no APEX
  packages. The controller app crashed at every boot on the missing service; the pull drops it
  and the feature that its APEX declares (`framework-devicelock.jar` stays in BOOTCLASSPATH).
- Vendor APEXes keep their labels (erofs-utils 1.8 extracts xattrs; Cuttlefish's `restorecon` of
  `/vendor` is dropped), else init starts none of their HALs (USB: system_server waited for it).
- The kernel says it is 6.1 to Android, with the `/proc/config.gz` that the framework's
  compatibility matrices ask of 6.1 (`internal/kernel/kconfig.go`); vendor's fingerprint is
  system's. Else Android says at every boot that the device has "an internal problem".
- `BACON_TRACE_SEGV=1` prints crashes and aborts (message and frames), failed binder
  transactions, and who closed a descriptor that is closed twice.
- On Windows on ARM64 (Snapdragon X2), the same commands boot to the home screen,
  `sys.boot_completed` within 60 s, from the image of `bacon android pull`.
  It took `/proc/self/fd/N` of an `O_PATH` descriptor being its file whatever the file is: init
  sets the modes of the sockets it binds through bionic's `fchmodat(AT_SYMLINK_NOFOLLOW)`, which
  chmods that link, and without it `property_service` stayed 0755 and no service but root's could
  set a property (the boot waited for `servicemanager.ready`).

- The hardware buttons and rotation: a toolbar beside the viewer's window (a child window, as the
  SDK emulator's) and the viewer's Device menu press power (Cmd-P, and a long
  press), volume (Cmd-Up, Cmd-Down), back (Cmd-Delete), home (Cmd-Shift-H) and overview (Cmd-O) on
  the keyboard device, and turns the device (Cmd-Left, Cmd-Right), as the SDK's emulator does;
  `bacon android key NAME power` and `bacon android rotate NAME left` do the same. The screen keeps
  the rotation (`screen.Server.Rotation`) and tells every viewer, which shows the panel turned in a
  window of the other aspect and turns touches back; Android hears of it as its user rotation
  (`settings put system user_rotation`, with the accelerometer's off), so that apps that ask for an
  orientation (the launcher's portrait) keep it, as on a turned phone.
- The viewer on Linux (`internal/screen/view_linux.go`, `vk_linux.go`, `xcb_linux.go`): an X window
  through libxcb (purego), Xwayland on a Wayland desktop, drawn with Vulkan: a quad of the screen's
  texture, turned as the device is, and one of the viewer's own picture over it (the toolbar on the
  right of the window, its tooltips, its dialogs (Shut Down; Devices, what the device has of the
host's, as the screen says); `ui_linux.go`). The shaders are
  `internal/screen/shaders`, their SPIR-V committed beside them. Each draw waits for the GPU, and
  then the frame is shown: its buffer is the guest's again. The first GPU that can present on the
  window is used (Mesa's device-select layer orders them), else lavapipe. The toolbar's hardware keys
  are down for as long as the mouse's button is (a long press of power is one); its shortcuts are
  Ctrl+Shift with P, Up, Down, Backspace, H, O, Left and Right, L (Location: the map) and I
  (Devices), which do not reach Android. Input
  through XInput 2 where the server has it: the touchpad's scrolling is a finger that drags (ended
  120 ms after the last motion, as X tells no end), a wheel's notch a short swipe, a pinch (XI 2.4)
  or Ctrl with the wheel two fingers, a swipe of three fingers back or forward, touch screens their
  fingers; without it the core protocol's wheel buttons. X's key codes are evdev's plus 8, and keys
  that repeat are dropped (the guest repeats them). `TestView` with `BACON_TEST_VIEWER=1` and a
  display opens the window and reads its pixels back; Xvfb with lavapipe will do
  (`VK_DRIVER_FILES=/usr/share/vulkan/icd.d/lvp_icd.json`).

### Step 6: the host's GPU and video decoders

`bacon android pull` makes the same image do both, and bacon chooses by the container:

- Vulkan on the host's GPU: Mesa's Venus (`vulkan.virtio.so`, from bacon-contrib's
  `mesa-android` release, pinned by name and SHA-256 in `internal/androidimg`) goes into
  `/vendor/lib64/hw`. With the GPU, bacon adds `androidboot.hardware.vulkan=virtio` to the
  bootconfig, and ANGLE (so SurfaceFlinger and the apps' GLES) runs on Venus -> virglrenderer ->
  MoltenVK -> Metal (`virglrenderer-1.3.0-4` and later; its macOS patches in bacon-contrib), or on
  Windows -> the GPU's Vulkan driver (`virglrenderer-1.3.0-5` and later, with its `1001-windows-screen-buffers.patch`;
  `1.3.0-6` adds `1002-windows-adreno-shared-memory.patch`: on Adreno, importing a buffer that
  another device is drawing into, or freeing one that another device still uses, stalls the whole
  GPU, so virglrenderer waits for those devices and defers such frees; `1.3.0-7` fixes 1001's
  answer to `vkGetMemoryResourcePropertiesMESA`, whose result was left unset, so that apps'
  swapchains failed now and then). Without, SwiftShader
  stays.
- An Android container (`--device /dev/binder`) has what a phone has without more `--device`
  (`Spec.AndroidDevices`): the screen with its input (`/dev/dri/card0`), sound and the microphone
  (`/dev/snd`), the host's cameras (`/dev/video0`) and its location (`/dev/gnss0`). The labels
  `bacon.screen=off`, `bacon.sound=off`, `bacon.camera=off` and `bacon.location=off` leave one out
  (`-l bacon.location=off`); its `--device` brings it all the same.
- An Android container with a screen gets the GPU without `--gpus all` where bacon can serve it
  (`Spec.AndroidGPU`, `virgl.ScreensGPU`): on macOS; on Windows with a `virglrenderer.dll` that imports screen
  buffers (`virgl_renderer_resource_import_win32`), only the render node, not `/dev/dxg`; on Linux
  with `bacon-gpu`, `libvirglrenderer.so.1`, `virgl_render_server`, a Vulkan driver and a render
  node that the user may open. That is asked at each start, as are the host's other devices
  (microphone, cameras, codecs): a container made before virglrenderer was installed has the GPU
  when it starts again. Where it cannot, creating the container warns why (`bacon run` prints
  it), and the devices' list says it (`Spec.NoGPU`), as it draws on the CPU then. The label `bacon.gpu=off` keeps SwiftShader, without
  the warning.
- Android's time zone is the host's, at each boot, as with the SDK's emulator: bacon says it
  (`androidboot.bacon.timezone`: IANA's name from `$TZ` or `/etc/localtime`'s link, on Windows
  its zone's by CLDR's table, else `Etc/GMT±N`; the label `bacon.timezone` sets another), and the
  pull's `vendor/etc/init/bacon-timezone.rc` sets `persist.sys.timezone` from it once the
  persistent properties are loaded, before zygote. Images pulled before stay in UTC.
- `bacon android view` (and so `bacon android run`, also with `-d`) prints what the device has of the host's
  devices, as its screen says when a viewer connects (`screen.Server.Devices`, from
  `Kernel.Devices`, after the location in the mode message): the GPU (and why there is none, if
  this host can tell), sound, cameras, location and the hardware's video codecs.
- Windows: the guest's Venus has swapchains (`VK_ANDROID_native_buffer`) only with dma-buf
  import and linear DRM format modifiers, which virglrenderer emulates. bacon allocates each dumb
  buffer in Vulkan memory of the GPU that ANGLE would take (discrete, else integrated), exportable
  as an `OPAQUE_WIN32` handle (`screen.NewGPUBuffer`); virglrenderer imports that handle where the
  guest imports the buffer's dma-buf, and the viewer imports it too, so frames are not copied
  through the CPU. The GPU lays out linear images itself (rows of 64 bytes on the Adreno), so
  gralloc's rows must be those: bacon's kernel pads the rows of dumb buffers to 64 bytes with the
  GPU, and the pull stops minigbm from rounding the width up to 64 pixels first (a buffer
  922 pixels wide had rows of 960, which the Adreno cannot take: SystemUI aborted with "failed to
  do deferred gralloc buffer bind"). Android 17's minigbm (the SDK's vendor) rounds it up too, in
  its virtio-gpu backend without 3D and in its dumb buffers, which the pull also stops
  (`minigbmRows`, arm64 and x86_64): a 600-pixel texture had rows of 2560 bytes where the
  Adreno's are 2432, and SurfaceFlinger aborted on it ("Could not create EGL image"). Linux's AMD
  GPUs have rows of 256 bytes, which 64 pixels of 4 bytes always are. `BACON_DEBUG_GPU=1` prints the memory type, and
  `BACON_TRACE_VIRGL=1` all of virglrenderer's log (warnings and errors always go to the log).
- Video: the emulator's Codec2 decoders (`c2.goldfish.h264.decoder`, `c2.goldfish.hevc.decoder`)
  come from the SDK's vendor with their init script, VINTF manifest and seccomp policy;
  they talk to the host through `/dev/goldfish_address_space`, where bacon decodes with
  hwmediacodec (VideoToolbox on macOS, Media Foundation on Windows). bacon turns on those the host
  decodes in hardware, with `androidboot.qemu.hwcodec.{avcdec,hevcdec}=2` (Windows decodes HEVC only
  with the "HEVC Video Extensions"). The codec lists keep H.264 and HEVC, the goldfish
  HEVC decoder among the decoders. minigbm is patched (only the known Android 14 library; any other
  is left alone): minigbm scans out NV12 (`BO_USE_SCANOUT`), as Chrome asks
  for its video frames; and the flexible YUV format is YV12 for buffers of the CPU and a decoder
  alone, as the emulator's gralloc has it (NV12 stays for the GPU, the display and cameras). The
  decoders copy each frame into such a buffer plane by plane, without the layout's column step,
  for apps that read the frames (MediaCodec's ByteBuffers, ImageReader): into NV12 V went over U.
  The frames that apps read are those of ffmpeg, byte for byte, in H.264 and HEVC.

- AV1, and the encoders: bacon's own Codec2 HAL (`android.hardware.media.c2@1.2-service-bacon`,
  bacon-contrib's `codec2-android`, pinned by name and SHA-256 in `internal/androidimg`) offers
  `IComponentStore/default1`:

  | Component | Codec type | On the host (hwmediacodec) |
  |---|---|---|
  | `c2.bacon.av1.decoder` | 4 | the AV1 decoder (Apple M3 and later; Media Foundation's AV1 Video Extension) |
  | `c2.bacon.avc.decoder`, `c2.bacon.hevc.decoder` | 2, 3 (the emulator's) | VideoToolbox, Media Foundation |
  | `c2.bacon.avc.encoder`, `c2.bacon.hevc.encoder` | 5, 6 | VideoToolbox, Media Foundation |

  Only the codecs that the host has are on: bacon asks hwmediacodec (`Probe`) once and sets
  `androidboot.bacon.codecs` (bacon's HAL registers those alone) and
  `androidboot.qemu.hwcodec.{avcdec,hevcdec}` (goldfish's). A Mac without an AV1 decoder (M1, M2)
  has no `c2.bacon.av1.decoder`, and Android's own codecs serve what the host has not.
  `BACON_MEDIA_CODECS=avcdec,avcenc` (in the environment of `bacon serve`) keeps only those.
  They go through the same `/dev/goldfish_address_space`; the emulator has no AV1 decoder and no
  hardware encoders. The pull puts its service, rc, VINTF manifest and codec list into vendor with
  the goldfish service's owner, mode and labels, and `media_codecs.xml` includes the list first, so
  Android picks bacon's codecs first. The decoders' pictures are those of ffmpeg and dav1d byte
  for byte, and Chrome plays AV1 through `c2.bacon.av1.decoder`. The encoders take frames from a
  Surface (screenrecord records through `c2.bacon.avc.encoder`) or from byte buffers of YUV 4:2:0.
  With the flexible format those buffers are the YV12 of gralloc itself, as on the emulator:
  `slice-height` is then 1.25 times the height, and apps that write I420 by the stride and slice
  height alone, not by the image's planes, should ask for `COLOR_FormatYUV420Planar` or
  `SemiPlanar`, which the framework copies. YouTube still sends Chrome VP9 (640x360 to the mobile
  site), which Chrome decodes with its own libvpx: the host has no VP9 decoder.
- Video on Windows: Codec2 has no more than four H.264 frames on their way to the decoder (its
  smoothness factor; bacon's component tells of no output delay) and waits for a picture before it
  sends more. Media Foundation's H.264 decoder held its pictures until its DPB was full (the first
  after 15 access units), and Chrome's video stayed black at 0:00: hwmediacodec runs it in
  low-latency mode, and bacon holds no pictures back for reordering behind a decoder that orders
  them itself. Chrome then plays H.264 through `c2.bacon.avc.decoder` (Snapdragon X2: AVC and
  AV1 decoders, AVC and HEVC encoders; HEVC decoding needs the "HEVC Video Extensions").

- Cameras: in an Android container (or with `--device /dev/video0`), `/dev/video0` and `/dev/video1` are the host's camera
  (hwcamera: its default one, macOS's chosen in Control Center, or its first that is not virtual)
  as Android's back and front ones: V4L2 capture devices as a USB camera's, with motion JPEG
  frames of its landscape modes up to 1080p, whose bus_info tells the facing (`bacon:back`). A
  phone has both, and apps look for them; a Mac's iPhone camera gives pictures only when the
  iPhone is at hand, and is left out. bacon's camera HAL (bacon-contrib's `camera-android`:
  AOSP's external camera provider, as `ICameraProvider/internal/0`, with the facing and a session
  that stops all of its threads; pinned in `internal/androidimg`) serves them, and the pull takes
  out the emulator's provider and its made-up cameras: no camera on a host without one or
  with `bacon.camera=off`. A camera that gives no frame in 5 s fails (EIO), as one that
  macOS does not allow; macOS asks once, for bacon's shim (by its own Info.plist), and keeps the
  answer for a build signed with a lasting identity (an ad-hoc signed build asks again). JPEG
  stills are gralloc's BLOBs, dumb buffers of bytes. The cameras are a phone's: the back one's
  sensor is at 90 degrees, the front one's at 270 (the HAL says so), and apps turn the frames by
  that and the device's rotation. The host's camera does not turn with the device, so bacon
  turns its frames as such a sensor would see them, by the screen's rotation (`bacon android
  rotate`): on a portrait screen it opens the host's portrait mode (macOS has both) and turns
  it a quarter, uncropped; on a landscape one the landscape mode as it is, or turned over
  (reverse landscape); a host without a portrait mode is cropped to the aspect. AOSP's Camera
  app shows the preview upright and unstretched either way and saves its photos into the shared
  storage, whose EXIF orientation follows the accelerometer (below).
  On Windows the container's process may not open the camera (its restricted token: Media
  Foundation's activation fails with `0x8007000e`), so bacon serve opens it and sends the
  container JPEG frames, one for each that the container asks for (`container/media.go`); those
  are not turned with the device.

- Sensors: the SDK emulator's (`android.hardware.sensors@2.1-impl.ranchu` under AOSP's multihal,
  in place of Cuttlefish's example HAL, whose readings never change, and its hinge). The HAL asks
  the emulator over vsock: bacon's kernel has `AF_VSOCK` stream sockets in Android containers,
  whose connections to the host's ports (CID 2) host code serves (`Kernel.ServeVsock`); port 5000
  is the emulator's qemu pipes, of which bacon has `qemud:sensors` (`goldfish_sensors.go`), and
  `multidisplay`, which stays open and says nothing: Android 17's MultiDisplayProvider waits on it
  for the emulator's other displays, and crashed twice a second on a pipe that closed. The
  device stands still, held as its screen is turned: gravity and the magnetic field turn with
  `bacon android rotate` (accelerometer (0, 9.81, 0) upright, (9.81, 0, 0) at 90 degrees),
  through the angles between in 0.3 s, the shorter way, with the gyroscope feeling the turn
  (about z); the others read a quiet room. Apps that ask the accelerometer how
  the device is held (the Camera app's photos) agree with the screen; the screen itself still
  follows `user_rotation`, not the accelerometer. Other vsock ports refuse the connection, and a
  socket that listens (Cuttlefish's adb proxy) waits for no one.

- Location: in an Android container (or with `--device /dev/gnss0`), Android's GPS is where the
  host is (hwsensor: Core Location, GeoClue, Windows.Devices.Geolocation), or at a place that was
  set. Cuttlefish's GNSS HAL (`android.hardware.gnss-service.example`) asks `/dev/gnss1`, which its
  init links to `/dev/hvc7`, once a second (`CMD_GET_LOCATION`), and bacon answers with the host's
  last fix as a `Fix,GPS,...` line. bacon serve asks the host, from the first time the HAL opens the
  device on, and sends the container its fixes: Windows does not tell a container's process (its
  restricted token) where the computer is. With `bacon.location=off`, or until the host gives a fix,
  the HAL reports its made-up place in Mountain View. Windows asks no question: Settings > Privacy &
  security > Location must let desktop apps have it; macOS asks once, for bacon (its Info.plist says
  why). Google Maps then shows the host's place. A place can be set instead, and the host is not
  asked while it is: `bacon android location NAME LAT LON [ALT]` (`host` to follow the host again;
  no place: where it is), or the viewer's map (Device > Location…, Cmd-L, on macOS: a window with a
  web view; on Linux the toolbar's pin, Ctrl+Shift+L: the user's browser, through xdg-open; of Leaflet and OpenStreetMap's tiles, which the viewer's process serves on its loopback
  port, under a random token, and fetches through itself: tiles kept a week in the user's cache,
  Nominatim's search at most once a second). The screen's protocol carries the location
  (`screen.Location`, in the mode message and msgLocation), as it carries the rotation.

- Text and the clipboard: bacon's input method (bacon-contrib's `ime-android`, `BaconIme.apk` in
  `vendor/app/BaconIme`), which bacon makes the input method in use once Android has booted
  (`container/android_ime.go`: `ime enable` and `ime set`; on the first boot, then
  `persist.bacon.ime` says it was done, and the user's choice holds). It
  connects to `/dev/bacon_ime`, which the kernel serves (`kernel/ime.go`) and joins to the screen's
  viewers (`screen.IMEMessage`, msgIME): messages of a type byte and a payload, passed as they are.
  The macOS viewer's view is an NSTextInputClient (`screen/ime_darwin.go`): while Android has an
  editor, keys go to macOS's input methods, whose text goes to the input method in Android, composed
  text inline (`setComposingText`) and then committed: Japanese and other languages, the emoji
  picker, dictation. Keys that are no text (Return, Delete, the arrows) and keys while there is no
  editor go to Android's keyboard as they are. The clipboards follow each other: the Mac's goes to
  Android when the viewer comes to the front or Android's editor changes, Android's comes to the Mac
  when it changes (Android lets the input method in use read it in the background). There is no
  keyboard on the screen. The Linux viewer (`screen/ime_linux.go`) does the same with IBus, over
  D-Bus (`screen/ibus_linux.go`): IBus's own bus (`IBUS_ADDRESS`, or the address file that
  ibus-daemon writes for the display), else IBus's portal on the session bus, which Fcitx 5 serves
  too. While Android has an editor, keys go to IBus (`ProcessKeyEvent`, with keysyms from X's
  keyboard mapping, `screen/keysym_linux.go`); its preedit goes to Android as composed text, what it
  commits as text, and keys it does not take to Android's keyboard as they are. Without IBus, keys
  go to Android's keyboard as before. The clipboard is X's CLIPBOARD selection (Xwayland's on
  Wayland, `screen/clip_linux.go`): asked for when the window gets the keyboard or Android's editor
  changes; Android's is the window's to give while no other client takes it. The Windows viewer
  (`screen/ime_windows.go`) does the same with IMM32: while Android has an editor, the screen's
  window has an input context, whose composition (WM_IME_COMPOSITION) and result go to Android, its
  candidates shown by Android's cursor; keys that make characters (WM_CHAR) go as text, those that
  make none (Return, Backspace, the arrows, Ctrl and a letter) as keys; with no editor the window
  has no input context and keys are keys. Its clipboard goes to Android when the viewer is
  activated, Android's editor changes or a key is pressed in it, if it changed.

- Shared storage: `/dev/fuse` and `mount -t fuse` (protocol 7.31): vold mounts the emulated
  volume and MediaProvider serves it, so that `/storage/emulated/0` has its folders. No
  passthrough nor FUSE-BPF (their ioctls are ENOTTY), so MediaProvider reads and writes through
  the daemon.

- Microphone: with sound (an Android container, or `--device /dev/snd`), the ranchu audio HAL
  records from ALSA's capture device, which bacon feeds from the host's microphone through
  hwcamera's audio package. macOS asks once for the microphone too. On Windows bacon serve records,
  as it opens the camera (WASAPI fails under the restricted token too), and sends the container the
  samples. A host without a microphone (or `--device /dev/snd/pcmC0D0p`, playback only) has no
  capture device, and Android is a device without one: the kernel gives it the vendor SKU `nomic`
  (`androidboot.product.vendor.sku`), for which the pull adds `vendor/etc/permissions/sku_nomic`
  (no `android.hardware.microphone`) and `vendor/etc/audio/sku_nomic` (the vendor's audio policy,
  without its built-in microphone), so that apps see no microphone rather than record silence. The
  same image serves both.

Run (the GPU, the sound, the cameras and the rest come without options; `--label bacon.gpu=off`
for SwiftShader):

    bacon run -d --name android android:14      # android:34 then; bacon android run android:14 now

`dumpsys SurfaceFlinger` then says `ANGLE (Apple, Vulkan ... (Virtio-GPU Venus (Apple M3)) ...)`,
and Chrome plays H.264 through `c2.goldfish.h264.decoder`. The image made by `bacon android pull`
alone does this; nothing is copied in by hand. On Windows on ARM64 (Snapdragon X2, the Adreno X2-45)
it says `ANGLE (Qualcomm, Vulkan 1.3.295 (Virtio-GPU Venus (Qualcomm(R) Adreno(TM) X2-45 GPU)))`:
the boot, the launcher and Chrome draw on the GPU. Images pulled before the pull stopped minigbm's
padding have to be pulled again.

### The image, in Go

`bacon android pull` needs neither Python nor containers nor tools on the host. `internal/androidfs`
reads the downloads where they are, as io.ReaderAt: sparse images, GPT disks, super partitions (LP
metadata), vendor_boot, and read-only ext4 (extents, block maps, inline data, xattrs) and EROFS
(compact and extended inodes, plain, inline, chunked and LZ4-compressed data with compacted or full
indexes, shared and inline xattrs). Only the deflated images of the zips are unpacked first (about
6 GB, removed afterwards; `--keep` keeps them). `internal/androidimg` assembles the root file system
as a tree of those files (each read when the tar is written), with what bacon changes, flattens the
APEXes (read in place: their payloads are stored), and writes one layer into the store.

The readers give what debugfs and fsck.erofs gave, file by file (contents, modes, owners, SELinux
labels), for the four partitions of the SDK and Cuttlefish's vendor and odm; the root file system
has the same 5481 entries as that of the scripts it replaces. It keeps what those lost: the labels
and modes of the files it edits, and the labels of the links it makes again.

### Apps

`bacon android install`, `launch` and `logcat` need no adb:

    bacon android install --launch android game.apk   # installed com.example.game, started it
    bacon android logcat -p com.example.game android  # its lines until Ctrl+C

- `install` gives each APK to `pm install -r -g -S SIZE` on its standard input, as adb does, and
  tells the packages that are new. That takes splice(2) from the input of an exec, which is a
  pipe as fstat says.
- `launch` starts the launcher's activity of a package (`cmd package resolve-activity`).
- `logcat` runs `logcat` with the rest of the arguments, and kills it at Ctrl+C: the process of
  an exec outlives its connection. `-p` keeps the lines of the app's process (`--pid`, by
  `pidof`): `/proc/PID/cmdline` is the memory of argv, as on Linux, where zygote writes each
  child's name.
- `bacon exec` in an Android container runs as adb shell would: with the environment that init
  exports (`/init.environ.rc`, init.rc's `export` and the files of its `load_exports`, among them
  `/data/system/environ/classpath` with BOOTCLASSPATH), and as a child of init. Before, ART aborted
  in app_process without BOOTCLASSPATH (`uiautomator`, `monkey`), and crash_dump gave up on a
  crashed process whose parent was 0 ("invalid ppid: 0"): no tombstone.
  A script without `#!` (`monkey`), which execve refuses (ENOEXEC), runs in `/system/bin/sh`, as
  adb shell's sh runs it; its arguments stay as they are.
- binder's flush: a close of a descriptor of binder makes each thread of the process return from
  the read it waits in, as Linux's `binder_flush` (devFile forwards `Flush`). app_process closes it
  when its main returns (`IPCThreadState::stopProcess`), and its binder threads, which are not
  daemons, end on their next read; else ART's `DestroyJavaVM` waited for them, and `uiautomator
  dump` never ended.

An Ebitengine game (`ebitenmobile bind`, in an APK of its own) runs at 60 FPS on the GPU (GLES on
ANGLE on Venus). What Go logs goes to the tag `GoLog`.

On Windows system_server's watchdog killed it at times, a minute or two after the boot: a binder
thread that handled a death notice (`ActivityManagerService$AppDeathRecipient.binderDied`, with the
service's lock) stayed in the ioctl of a one-way call (`IApplicationThread.unstableProviderDied`),
which should not wait. Not understood yet.

### x86_64 on Linux

The same builds for x86_64 (the SDK's `x86_64-34_r14.zip`, Cuttlefish's `aosp_cf_x86_64_phone`
of build 17174556) make `android:14-x86_64` (`bacon android pull` on an x86_64 host, or `--arch amd64`
elsewhere; it pins both downloads by SHA-256), and it boots to the home screen on Linux with KVM (`sys.boot_completed` within 90 s
on an AMD laptop), shown by the Linux viewer; touches and keys work. SwiftShader draws it, or (with
virglrenderer and its render server installed) the host's GPU: `ANGLE (AMD, Vulkan 1.3.354 (Virtio-GPU Venus (AMD Radeon 880M
Graphics (RADV STRIX1))))`, with bacon-contrib's Venus for x86_64 (`mesa-android-26.3.3-d5382544707e08d6`).
The pull adds bacon's Codec2 HAL and camera HAL for x86_64 too (`codec2-android-14-35f0b0d0a677f037`,
`camera-android-14-f011baf44055b2e9`): `androidboot.bacon.codecs` is `avcdec,hevcdec,av1dec,avcenc,hevcenc`
there (hwmediacodec on VA-API; the host needs `libva2`), and Chrome plays H.264 through
`c2.bacon.avc.decoder`. What it took:

- `MAP_32BIT` (`internal/mm`): ART maps what it keeps in 32 bits (its low_4gb maps) with it on
  x86-64, and took the low half of the high address bacon gave: zygote crashed in its first class
  initializers.
- chmod through `/proc/self/fd/N` of an `O_PATH` descriptor changes the file (`magicFor`): init
  makes its sockets 0666 so (bionic's fchmod of an O_PATH descriptor fails with EBADF, as on Linux,
  and falls back to it). Before, they stayed 0755: servicemanager could not set its ready property,
  logd got no sockets.
- binder hands out one `BR_DEAD_BINDER` per read, as Linux: libbinder ran the second inside a
  one-way call that the first one's recipient made, with the window manager's lock held, and
  system_server deadlocked within a minute of booting (watchdog).
- The Cuttlefish x86_64 vendor has Bluetooth in APEXes (`com.google.cf.bt`, and its features in
  that of permissions), not in `/vendor/bin` and `handheld_core_hardware.xml`: the pull drops
  the APEX and both features wherever they are. Before, `bluetooth_le` stayed without a Bluetooth
  service, GMS's Nearby crashed for ever, and Chrome, which needs GMS's fonts, went with it.
- The pull's minigbm patch knows the x86_64 library too (`mov ecx, 0x60c0` of `dumb_driver_init`'s NV12, the
  one followed by NV21's): without it the goldfish decoder crashed on the block it did not get.
- A viewer's connection that closes with frames unread resets the screen's end, which lost what was
  still queued from the viewer (the release of `bacon android key`'s key): the client now reads to
  the end first.

With the GPU on Linux:

- The screen's buffers are the GPU's (`virgl.NewScanout`): bacon-gpu makes linear buffers with GBM
  on a render node, as dma-bufs, which bacon maps into the guest and the viewer maps to show; Venus
  imports them (`virgl.ImportShm`, a dma-buf). A memfd it could not: amdgpu imports no shared memory
  as host memory, and SurfaceFlinger aborted ("Failed to create a valid texture"). Their rows are of
  256 bytes, as AMD's linear images want (16 on macOS).
- bacon-gpu starts virglrenderer with THREAD_SYNC, as on macOS: without it no fence of a ring
  signaled, and SurfaceFlinger waited for its first one for ever (compute programs, which poll the
  GPU's feedback, did not notice).

Chrome's sandboxed renderers die and are restarted now and then (ActivityManager says "Scheduling
restart of crashed service"): they are not crashes. Chrome closes the channel of a renderer it no
longer needs (a spare one, one that a navigation replaced), which exits by itself (`ExitChildProcess`,
status 0, no signal), and ActivityManager, which still had it bound, calls that a crash.

Left on x86_64: toybox's `grep -iE` with bytes above 0x7f in its input faults in bionic's regex at
random (x86_64's char is signed, an index goes negative; arm64's is unsigned), Android's own bug:
not bacon's to fix. `grep -E` without `-i` does not.

### Android 17

`bacon android pull` makes `android:17-ARCH` (and `android:17`, the default image) of the SDK's
Android 17 image with Google APIs (`x86_64-37.0_r08.zip`, `arm64-v8a-37.0_r08.zip`), vendor too:
the emulator's vendor runs graphics in the guest now (minigbm, the ranchu composer on DRM, the
system's ANGLE), so no Cuttlefish build is needed (`androidimg.ReleaseOf`; `pull 14` makes
Android 14's). On x86_64 it boots to the home screen (`sys.boot_completed` within 100 s), with
Google Play services: on the host's GPU (Venus), or without it on SwiftShader (bacon-contrib's
swiftshader-android, `vendor/lib64/hw/vulkan.pastel.so`). bacon-contrib's HALs for it: Codec2 as an
AIDL service (`codec2-android-17`, `IComponentStore/default1`; screenrecord encodes H.264 and HEVC
with it), the external camera provider of AOSP 17 (`camera-android-17`, which replaces the
emulator's two), and the input method (as Android 14's; bacon selects it once the shell runs,
which is after apexd). On Windows on ARM64 (the Adreno X2-45) arm64 boots to the home screen in
about 100 s, on the GPU (`ANGLE (Qualcomm, Vulkan 1.3.295 (Virtio-GPU Venus (Qualcomm(R)
Adreno(TM) X2-45 GPU)))`) or on SwiftShader. On macOS (an M1, macOS 27) `bacon android run`
makes arm64's image and boots it to the home screen in about 72 s on the GPU (`ANGLE (Apple, Vulkan
1.1.357 (Virtio-GPU Venus (Apple M1)), venus-26.3.3)`), with the time zone, cameras, sound and
VideoToolbox's codecs; a stopped container boots again in about 36 s. With `-l bacon.gpu=off`
it boots in about 82 s on SwiftShader (`ANGLE (Google, Vulkan 1.3.0 (SwiftShader Device (LLVM
16.0.0)))`). That takes the
virglrenderer pinned in `tools/package` (`virglrenderer-1.3.0-7`): with `1.3.0-2` (in packages
made before `1.3.0-4`, December 24) Venus has no `VK_KHR_swapchain`, ANGLE fails and SurfaceFlinger aborts
in a loop ("no suitable EGLConfig found"), with no warning from bacon, which finds the library
there. What it took:

- APEXes: Android 15 and later's apexd takes no flattened APEXes. The image keeps the APEX files,
  and apexd activates them as on a device: loop devices (made on demand, with nodes in
  `/dev/block`; `loop.go`) and read-only ext4 and EROFS mounts of them (`blockfs.go`, read with
  `internal/androidfs`). No device-mapper: apexd mounts pre-installed APEXes without verity.
- Mount namespaces: init's `unshare(CLONE_NEWNS)` makes its bootstrap and default namespaces,
  which share their mounts but under `/apex` and `/linkerconfig` (as Linux's shared propagation
  with those private): the processes started first have the bootstrap APEXes and linker
  configuration, the rest all. `/proc/PID/ns/*` open as the namespace, and `setns` joins it.
  `bacon exec` runs in the default namespace.
- Paths: `/proc/self/fd/N` of an `O_PATH` descriptor (and of one opened through a magic link)
  reads the path the links led to, which bionic's `realpath` and the linker take the program's
  path from (Android 14's `/apex/NAME` links to flattened APEXes stay under `/apex`, as bind
  mounts would); per-process `/proc` entries keep their inode numbers, which `realpath` checks.
- Boot: the root is a device's in `/proc/mounts` (`overlay_remounter` remounted overlayfs and
  aborted), cgroup v1 mounts take (init stopped at the first controller), init starts without a
  shell (the shell's linker is in an APEX), `/dev/ashmem<boot_id>`.
- eBPF and netd: the kernel says it is 6.1.57 (NetBpfLoad's least), programs report a JIT
  length, local storage maps (`sk_storage`) and maps made without `CAP_BPF` once bpfloader set
  `kernel.unprivileged_bpf_disabled` to 0. bacon runs no BPF programs: netd checks its cgroup
  sockopt programs with an option of theirs (`0xad01d01`), which the kernel answers as they would
  (a socket's storage). `NETLINK_XFRM` answers as a kernel without IPsec state.
- The image: `bacon-ranchu.rc` sets the composer's modes (`ro.vendor.hwcomposer.*`) and the
  density from the boot parameters; the display calls itself `virtio_gpu` for the emulator's
  composer (`androidboot.bacon.drm`); no Thread radio (its simulated HAL made system_server crash
  without a TUN device).

- The network: the emulator's is its Wi-Fi, and its eth0 a link to the emulator alone. So the SDK's
  vendor declares no `android.hardware.ethernet` (without it EthernetService does not run), and its
  overlay `goldfish_overlay_connectivity_google` makes eth0 a restricted network
  (`config_ethernet_interfaces` `eth0;11,12,14;;`: no `NOT_RESTRICTED`), which no app's request
  takes: Android had no default network, and apps said they were offline. The pull adds the
  feature and drops the overlay (`addEthernet`), and eth0 is a validated network for all, as on
  Cuttlefish's vendor. Images pulled before have to be pulled again.
- `/proc/PID/maps`: Linux ends the inode with a space also where no name follows (`mapsLine`).
  crashpad reads the inode up to that space, and without one read on into the next line ("format
  error"), so Chrome's crash reports had no memory map.
- Chrome died by SIGTRAP (a CHECK of `libmonochrome_64.so`) right after its first-run screen on
  macOS (M1), on the GPU and on SwiftShader alike. Traced (its process's system calls alone), it
  was two things that Linux refuses and bacon took:
  - memfd seals: `F_ADD_SEALS` and `F_GET_SEALS` answered 0 and kept nothing. Chrome seals its
    read-only shared memory with `F_SEAL_FUTURE_WRITE` and checks that `F_GET_SEALS` says so. The
    seals are now the inode's (`seals.go`), as Linux's mm/memfd.c: a memfd without
    `MFD_ALLOW_SEALING` has `F_SEAL_SEAL`, `MFD_NOEXEC_SEAL` `F_SEAL_EXEC`; write, truncate,
    fallocate and shared writable mappings are refused (EPERM) as the seals say, and a shared
    mapping made under a write seal may not be made writable (`mm.MapNoMayWrite`, Linux's
    `VM_MAYWRITE` cleared: EACCES). Linux's EBUSY for `F_SEAL_WRITE` over writable mappings that
    exist is not done.
  - Flags that do not exist: mojo (`channel_linux.cc`) asks whether the kernel has memfd_create
    and eventfd2 by calling them with flags of `~0`, and PCHECKs that they fail with EINVAL. bacon
    gave a descriptor for both. Both check their flags now.

  The SIGTRAP came to debuggerd as `SI_USER`: crashpad's handler raises it again
  (`rt_tgsigqueueinfo`) after it has written its report. Chrome now opens pages, on the GPU.

### Android 16

`bacon android pull 16` makes `android:16` of the SDK's Android 16 image with Google APIs
(`arm64-v8a-36.1_r04.zip`, `x86_64-36.1_r04.zip`): 36.1's vendor has minigbm and the ranchu
composer on DRM, as 37's (36_r07's and 35_r09's do not: their gralloc is gfxstream's alone).
bacon-contrib's Venus, SwiftShader and input method go in; its Codec2 service and camera provider
are built for Android 17 (`libcodec2_aidl` V2, libc++ symbols 16 lacks) and do not link, so 16
has neither (they need builds for 16). On macOS (M1) arm64 boots to the home screen in about 60 s
on SwiftShader. x86_64 is not tried. What it took:

- Compressed APEXes: Google's APEXes in 16's system are `.capex` (and `.apex` files holding an
  `original_apex`). apexd decompresses them into `/data` and activates them with dm-verity, which
  bacon has not: odsign then found no `libstatspull`. The pull puts the `original_apex` in their
  place (`decompressAPEXes`, read from the zip when the image is), as `.apex`.
- netd's BPF lock: netd locks its maps with OFD locks at the map's id, on the descriptor of each
  map, and checks (`bpfLockTest`) that a second descriptor of the same map conflicts: on Linux all
  BPF descriptors share one anonymous inode. bacon's BPF descriptors had none, the locks took
  and netd aborted in `BpfHandler::initMaps`. They lock on one inode now (`bpfState.anon`).

Android 15 is not there: the SDK's 35 images have gfxstream's gralloc alone. It needs Cuttlefish's
vendor for 15, as 14 has, or the HALs of 36.1's vendor put in.

### Google Play

`bacon android pull --play` makes `android:17-play` of `google_apis_playstore`
(`arm64-v8a-37.0_r08.zip` of that directory, `x86_64-37.0_r08.zip`; the downloads are kept as
`playstore-*.zip`, and the license is the one of that directory's `sys-img2-4.xml`). It is a user
build (`ro.adb.secure=1`, `ro.debuggable=0`): SELinux is enforcing as bacon's selinuxfs says, adbd
takes only keys it knows, and there is no `adb root`. bacon writes the host's adb public key
(`$ANDROID_USER_HOME` or `~/.android/adbkey.pub`; else derived from `adbkey`, as `adb keygen` does)
to `/adb_keys` at each start (`container.HostADBKeys`), so adb is allowed without the dialog. On
macOS (M1) it boots to the home screen in about 50 s on SwiftShader, the Play Store opens to its
sign-in, and Google's sign-in page comes. A sign-in stays, as `/data` does.

### adb

adbd's 5555/tcp is published on `127.0.0.1`, at the first odd port of 5555-5585 free with the one
below it (the console's), as the SDK's emulators: adb's server looks at those by itself and calls
them `emulator-(port-1)` (`api.withADB`, the host port `emulator` claimed by `claimPorts`). Not for
nested containers, not with `-p 5555:...` (the user's), not with the label `bacon.adb=off`. Tried
on 17 and 16: `install` (incremental fails, then streamed), `shell`, `push` and `pull` (50 MB at
about 170 MB/s), `forward` and `reverse`, `root`, and jdb on `jdwp:PID` of a debuggable app.

The radio: the SDK's RIL (`android.hardware.radio-service.ranchu`) talks to the emulator's modem,
which there is not; com.android.phone hung (ANR every 15 s or so). The pull drops it with the
other radio HALs and the telephony features (`android.hardware.telephony*`, telecom stays).

### Sleep

`bacon android view` (and `run`, which views) holds a lock file `BACON_HOME/viewers/ID/PID` while
its window is open. When the window closes (`screen.Options.OnClose`: on macOS before AppKit's
terminate, elsewhere after `View` returns) and no other viewer holds one, it presses
`KEYCODE_SLEEP`, waits (3 s at most) for `dumpsys power` to say the device is not awake, and
pauses the container. `view`, `run` and `adb` unpause it and press `KEYCODE_WAKEUP`; the monotonic
clock went on meanwhile, and no watchdog fired after minutes. Not with the label
`bacon.sleep=off`, and not after the viewer's Shut Down.

### Stop

Android's init runs without `CAP_SYS_BOOT` (`CapSet.WithoutReboot`, process 1 only), so that it
knows it is in a container (`IsRebootCapable`): the stop signal (SIGTERM from outside) then shuts
Android down as `shutdown,container`: services get SIGTERM, then SIGKILL, vold unmounts, and init
exits 0 instead of calling reboot(2). With the capability it ignored the signal, and every stop
waited 10 s and killed it. The shutdown waited too: libprocessgroup polls `cgroup.events` for
POLLPRI to see a killed service's cgroup empty before it removes it, and bacon's never fired, so
each SIGKILL waited for its 2.2 s timeout (4 of them: about 9 s). Now `cgroup.events` is ready
for POLLPRI after processes left or moved, until it is read, as kernfs files are. A stop takes
about 1.5 s. The stop timeout of Android images is 30 s (`Ctr.StopTimeout`), for when services
are slow (init's own timeout for them is 6 s).

### Memory

lmkd kills cached apps when memory runs low, and learns of it from the kernel: triggers on
`/proc/pressure/memory` (PSI: "some 70 ms in 1 s", "full 700 ms in 1 s"), then `/proc/meminfo`,
`/proc/vmstat` (reclaim counters) and `/proc/zoneinfo` (watermarks). bacon had PSI at 0 and no
zoneinfo, so lmkd never killed, and when `-m` ran out bacon killed the process that faulted, which
could be servicemanager (adj -1000) and then the whole container. Now (`kernel/mempressure.go`,
`kernel/oom.go`, `vm/pressure.go`):

- Watermarks as Linux computes them from the memory size (min from `min_free_kbytes`, low and
  high 0.1% of memory above). A ticker (100 ms, Android only) is kswapd: below low, it reclaims
  image file pages from the page cache up to high. Reclaim and refaults (an evicted page read
  again, from a window of 64K evicted pages) are counted in vmstat; the cache is `Cached` and
  `Inactive(file)` in meminfo.
- Stall: each tick below low is "some", below min "full", plus the time allocations waited for
  reclaim. Averages every 2 s as Linux (avg10/60/300), triggers fire POLLPRI at most once a window.
- A fault of the program does not take the last of memory, below min: it waits there for memory
  (a full stall, which lmkd sees), leaving the rest for what the kernel allocates in system calls
  (a read's pages, a signal's frame), which cannot wait: without it, system_server died of SIGSEGV
  as lmkd killed. After 2 s of waiting, bacon's OOM killer kills as Linux's does (most memory,
  oom_score_adj counted, never -1000), and the thread waits 2 s more for the victim's memory.

With `-m 2g` and 18 apps started in turn (Chrome, Maps, YouTube, ...), lmkd killed cached apps
(adj 975 to 995: "min watermark is breached", "device is not responding"), bacon killed none, and
system_server stayed up. Before, bacon killed apps, then servicemanager, and the container ended.

Free memory goes back to the host in 16 KiB groups too, not only as whole 2 MiB chunks
(`vm/trim.go`): a group of guest pages free on two looks, 2 s apart, is discarded (`MADV_FREE`
on macOS, `MADV_DONTNEED` on Linux; nothing on Windows), and cleared when it is allocated again.
Chunks rarely empty (a page table or two stay in each), so before, little came back: an
android:17 with `-m 3g` has 640 MB trimmed after its boot, of 1.15 GB free. On macOS the pages
become inactive (reclaimable) rather than free: only unmapping a whole chunk from the VM frees
them. `BACON_TRIM_RAM=0` turns it off.

The APEXes' files come from the shared page cache (`pcache`), as the image's own files do
(`kernel/blockfs.go`). Android mounts each APEX's payload, an EROFS or ext4 image, from a loop
device, and what it maps from there (its libraries, ART's boot image) was read into each
container's own memory: 330 MB of an idle android:17. A file of such an image now has a key for
the cache, made from the image's place in its layer (or in the image it is in) and the file's
inode, so the cache holds it once for all containers, outside their memory. An idle android:17
with `-m 3g` uses 1.65 GB of guest memory instead of 1.92 GB, and keeps 63 MB of its own copies
(files that are not the images', as those written to `/data`). It fills 1.1 GB of the cache by
itself, and 1.6 GB with the 18 launcher apps started: of a cache of 1 GiB, as it was, 363 MB went
into its own memory instead. So the cache is 4 GiB by default on macOS, where its pages are the
system's to take back (below); 1 GiB elsewhere, where they are memory.

On macOS the cache is a file in the temporary directory instead of shared memory
(`pcache/pcache_darwin.go`), which Hypervisor.framework maps as well: its pages are the system's
file cache, written to the file in the background and then clean (after the boot above, 6 MB of
1 GB were not), so the system can drop them when memory runs low and read them again when they
are used, where shared memory could only be compressed or swapped out. Only the cache's index
takes its disk space at once (space for pages is taken as they are written, and a page that
finds the disk full is not cached). As the shared memory did, it stays when bacon ends (on the
disk now, up to its size), and the next bacon that finds all that used it gone starts a new one.

Memory that holds only zeros gets one shared page, read-only (`vm/zeropage.go`, `mm/zerosweep.go`,
`kernel/zerosweep.go`). An idle android:17 had some 290 MB of guest pages that were zero, 200 MB
of them backed by the host. Most were never written: a write fault also allocates the 7 pages
after it (anonAhead) and small new mappings are filled in whole (Prefault), so as not to leave
the VM for each. Turning those off gave back about 70 MB (Prefault) and 145 MB (anonAhead) for a
boot 3 s longer. So they stay, and instead:

- Read faults do not map it, as Linux's map its `ZERO_PAGE`: that saved only some 30 MB (programs
  write before they read), and memory read and then written faulted twice and flushed the TLBs
  each time, which without a hypervisor (the stub) made a test of munmap run past its 3 minutes.
- Every 30 s a sweep (as KSM with `use_zero_pages`) swaps the zero-filled pages of private
  anonymous memory for the zero page and frees them. It reads only pages the host backs already
  (`mincore`), since reading one it does not would make the host back it. A page that may be
  written is made read-only first, and checked again once every vCPU of its process has left the
  guest; pages still copy on write after a fork (zygote's heap, that the apps share) are read-only
  already. A sweep of an idle android:17 (about 100 processes) takes some 180 ms; while sweeps
  free less than 4 MB they come less often, down to every 4 min. `BACON_ZERO_SWEEP=0` turns it
  off, and Windows has none (no `mincore`).

An idle android:17 with `-m 3g` used 1.90 GB of guest memory with the zero-filled pages host-backed
at 240 MB. After the sweeps it used 1.74 GB, with 265 MB of mappings on the zero page and 35 MB
of zero-filled pages backed.

### bacon's own memory

What the container's bacon process holds besides guest RAM, from heap profiles of an idle
android:17 (`-m 3g`, on an M1 Air, 2 minutes after the boot), went from a footprint of 1287 MB to
531 MB:

- bpf map descriptors were always readable (the default of a file). system_server waits on two
  ring buffers with epoll, and its loops ran without a stop: 2.7 million epoll_waits in 10 s, two
  CPUs' worth, and a channel made by each. A ring buffer is readable when a program wrote to it,
  which never happens here, and other maps have no poll (POLLERR), as on Linux (`bpf_map_poll`).
  The process went from 216% of a CPU to about 20%, and its garbage from 160 MB/s to 25 MB/s.
- EROFS files that apexd mounts (APEX payloads) were decompressed whole at the first read and
  kept as long as they could be read: 206 MB. They are decompressed an extent at a time now, as
  they are read, with 4 MB of decompressed extents kept per file system (`erofsCompressed`).
- `/proc` made the directories of all processes at each lookup in it, and system_server reads
  `/proc/PID/...` of each process every few seconds (`vfs.Inode.GenLookup`: one name, one
  directory). The buffers of reference counts (memory use in `status` and `smaps`) and of
  regular file I/O come from pools rather than each call or each thread (hundreds of threads kept
  64 KiB each).

Go's heap goal is twice what is live (GOGC 100): live 144 MB, goal 325 MB. `GOGC=50` (in the
environment of bacon serve) makes that 240 MB, the footprint about 60 MB smaller, at about a
third more CPU at idle.

Base image candidates: Waydroid's LineageOS (made for a container, but its composer draws on
Wayland) or Cuttlefish (drm_hwcomposer on virtio-gpu, closer to the above).
