# Android (plan)

Partly implemented (steps 1 to 4 below). This is the plan for running Android on bacon: without a
Linux kernel, the same way as containers.

Android is a Linux userland. On bacon it would be what Waydroid is on a Linux host (Android in a
container on the host's kernel), with bacon as the kernel. The VM, the stubs and the system call
handling stay as they are. Android forks Zygote for every app, which suits bacon's fork and
copy-on-write. Images: arm64 on Apple Silicon and Windows on ARM64, x86_64 on Linux and Windows x64.

## Commands

```
bacon android run [IMAGE] [--name N] [-d] [--browser] [--headless]
                  [--size 1080x2400] [--dpi 420] [--gpu]
bacon android view NAME [--browser]
bacon android shell NAME [CMD...]
bacon android install NAME app.apk
bacon android push|pull NAME SRC DST
bacon android logcat NAME
bacon android ls | stop | rm
bacon android adb NAME -- ARGS...
```

- `run` starts the emulator as a container of `bacon serve` and opens the viewer, a process of its
  own (`bacon android view`). Closing the window puts it to sleep (see Decisions); `run` of a
  sleeping one wakes it. With `-d` it runs on, and `view` opens the screen later. `--headless`
  opens none (CI).
- `--browser` shows the screen in the browser instead of the viewer (see below).
- `shell`, `install`, `push`, `pull` and `logcat` need neither adb nor adbd: bacon is the kernel.
  `shell` is `bacon exec NAME /system/bin/sh`, `install` runs `pm install -S SIZE` with the APK on
  its standard input, `push` and `pull` copy through the file system as `bacon cp` does, `logcat` runs
  `logcat`.
- adbd's port 5555 is published on localhost, so that the adb of the SDK works too (Android Studio,
  Gradle's `connectedCheck`, scrcpy). `bacon android adb` runs that adb with `-s 127.0.0.1:PORT`.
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
bacon android images
bacon android pull 35                        # 35-google_apis, the host's ABI
bacon android pull 35-default
bacon android rmi 35
bacon android run 35 --name pixel            # pulls first if needed
```

- Names are references such as `android:35-google_apis-arm64`. They are ordinary images: `bacon
  images` lists them, `rmi` and disk usage work as for others.
- Pulling happens on the user's machine: the XML, the zip, its sha1, then the partitions unpacked into
  layers (`internal/layerfile`). New: read-only ext4 and EROFS readers in Go, super partitions (as
  lpunpack), sparse images.
- Not used: `kernel-ranchu` (bacon is the kernel) and the first-stage init of the ramdisk. bacon mounts
  the partitions and starts second-stage init, as Waydroid does.
- User data (`userdata`) is the container's writable layer or a named volume: what an AVD is to the
  SDK's emulator. It survives `stop` and `run`, `rm` resets it. Checkpoints would be snapshots.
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
- Windows: how Android gets GLES and Vulkan from `/dev/dxg` (Mesa's d3d12 driver?) is unexplored.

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
| Windows | HWND | D3D11 flip-model swap chain; a GPU copy per frame (DirectComposition for none) | section or shared NT handle, `DuplicateHandle` (bacon serve runs as the user) |
| Linux | X11 window through xcb (Xwayland on Wayland) | Vulkan: the GPU copies the buffer, imported as host memory (`VK_EXT_external_memory_host`), into a texture; amdgpu imports no shared memory, so there a staging buffer | each dumb buffer is a memfd; it goes over SCM_RIGHTS on a Unix socket of the abstract namespace named after the container's ID, either side checking that the other is the same user |

Rendering:

1. CPU (SwiftShader into dumb buffers). First: booting needs it anyway.
2. GPU. macOS: Venus -> MoltenVK, exported as IOSurface (`VK_EXT_metal_objects`) from the render
   server. Windows: D3DKMT allocations with shared handles.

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

- No Google Play at first. `google_apis_playstore` images are user builds, where SELinux presumably
  cannot be permissive: they would need SELinux in bacon (selinuxfs, labels in xattrs, enforcing).
  `default` and `google_apis` first.
- The app only launches.
- Closing the window puts the emulator to sleep rather than stopping it, as Android takes long to
  boot: the screen goes off (the power key, through evdev), then the container is paused
  (`Kernel.Pause`: no CPU, memory kept). `run` or `view` wakes it (unpause, power key); `bacon
  android stop` ends it. A sleeping emulator does not survive bacon serve or the host: a container
  with a screen cannot be checkpointed.
- The Docker API does not show Android containers: not in `docker ps`, not in compose. `bacon
  android` and the monitor (with the app's "Open screen") do.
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
5. Boot with SwiftShader to `sys.boot_completed`; adbd, `bacon android` commands.
6. `--browser`.
7. The Windows viewer, then Linux. Linux done (`internal/screen/view_linux.go`).
8. GPU rendering, macOS first.
9. Audio (tinyalsa, `/dev/snd`).

## Found so far

Android 14, `google_apis` arm64 (`arm64-v8a-34_r14.zip`), on an M3.

- The image: `system.img` is a GPT disk with `vbmeta` and `super`; `super` holds system,
  system_ext and product (dynamic partitions); `vendor.img` holds vendor. All ext4, except
  system_dlkm (EROFS, not needed). `tools/android/convert.sh` makes a bacon image of them.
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
  are memfds, on Windows bacon's own memory, which no viewer shows yet. A container with a screen cannot be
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
- Debugging: `BACON_TRACE_KMS=1` prints the DRM ioctls. `/kms -demo` of `testdata/kms` (built for
  Linux) draws until it is stopped, for looking at the viewer.

### Step 5 so far

With `--device /dev/binder --privileged`, `init selinux_setup` as the command (after making
`/dev/socket`), Android 14's init boots without rebooting: logd, servicemanager, hwservicemanager,
vold, keystore2, apexd (flattened APEXes), bpfloader, credstore and the HALs start; `bacon exec NAME
logcat` reads the log, tombstones included. What it took, besides binder and SELinux:

- SELinux from the image's policy (CIL): classes, permissions, domain transitions at exec and for
  `create` (typetransition, else `X_exec` to `X`); labels from the image (`tools/android/labels.py`
  keeps them, layers store them as xattrs), else from file_contexts; `SO_PEERSEC`.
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
SwiftShader, minigbm, composer3 on DRM. `tools/android` takes Cuttlefish's partitions out of its
sparse `super.img` (EROFS), makes them 64-bit only, adds `/bootconfig` (`androidboot.*`: graphics,
`fstab_suffix=bacon`) and an fstab that mounts `/data` as tmpfs. From the two downloads to the image,
in about 150 s:

    tools/android/convert.sh arm64-v8a-34_r14.zip WORKDIR android:34-hybrid-arm64 \
      aosp_cf_arm64_phone-img-17174556.zip
    bacon run -d --name android --privileged --device /dev/binder --device /dev/dri/card0 \
      --device /dev/snd android:34-hybrid-arm64 /system/bin/sh -c \
      'mkdir -p /dev/socket /dev/dm-user /mnt/vendor /mnt/product; exec /system/bin/init selinux_setup'
    bacon android view android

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
- Vendor APEXes keep their labels (erofs-utils 1.8 extracts xattrs; Cuttlefish's `restorecon` of
  `/vendor` is dropped), else init starts none of their HALs (USB: system_server waited for it).
- The kernel says it is 6.1 to Android, with the `/proc/config.gz` that the framework's
  compatibility matrices ask of 6.1 (`internal/kernel/kconfig.go`); vendor's fingerprint is
  system's. Else Android says at every boot that the device has "an internal problem".
- `BACON_TRACE_SEGV=1` prints crashes and aborts (message and frames), failed binder
  transactions, and who closed a descriptor that is closed twice.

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
  right of the window, its tooltips, the dialog of Shut Down; `ui_linux.go`). The shaders are
  `internal/screen/shaders`, their SPIR-V committed beside them. Each draw waits for the GPU, and
  then the frame is shown: its buffer is the guest's again. The first GPU that can present on the
  window is used (Mesa's device-select layer orders them), else lavapipe. The toolbar's hardware keys
  are down for as long as the mouse's button is (a long press of power is one); its shortcuts are
  Ctrl+Shift with P, Up, Down, Backspace, H, O, Left and Right, which do not reach Android. Input
  through XInput 2 where the server has it: the touchpad's scrolling is a finger that drags (ended
  120 ms after the last motion, as X tells no end), a wheel's notch a short swipe, a pinch (XI 2.4)
  or Ctrl with the wheel two fingers, a swipe of three fingers back or forward, touch screens their
  fingers; without it the core protocol's wheel buttons. X's key codes are evdev's plus 8, and keys
  that repeat are dropped (the guest repeats them). `TestView` with `BACON_TEST_VIEWER=1` and a
  display opens the window and reads its pixels back; Xvfb with lavapipe will do
  (`VK_DRIVER_FILES=/usr/share/vulkan/icd.d/lvp_icd.json`).

### Step 6: the host's GPU and video decoders

`convert.sh` makes the same image do both, and bacon chooses by the container:

- Vulkan on the host's GPU: Mesa's Venus (`vulkan.virtio.so`, from bacon-contrib's
  `mesa-android` release, pinned by name and SHA-256 in `convert.sh`) goes into
  `/vendor/lib64/hw`. With `--gpus all`, bacon adds `androidboot.hardware.vulkan=virtio` to the
  bootconfig, and ANGLE (so SurfaceFlinger and the apps' GLES) runs on Venus -> virglrenderer ->
  MoltenVK -> Metal (`virglrenderer-1.3.0-4` and later; its macOS patches in bacon-contrib).
  Without, SwiftShader stays.
- Video: the emulator's Codec2 decoders (`c2.goldfish.h264.decoder`, `c2.goldfish.hevc.decoder`)
  come from the SDK's vendor with their init script, VINTF manifest and seccomp policy (`mkroot.sh`);
  they talk to the host through `/dev/goldfish_address_space`, where bacon decodes with
  hwmediacodec (VideoToolbox on macOS). bacon turns them on with
  `androidboot.qemu.hwcodec.{avcdec,hevcdec}=2`. `codecs.py` keeps H.264 and HEVC in the codec
  lists, the goldfish HEVC decoder among the decoders; `minigbm.py` lets minigbm scan out NV12
  (`BO_USE_SCANOUT`), as Chrome asks for its video frames (it patches only the known Android 14
  library, and leaves any other alone).

Run with the GPU:

    bacon run -d --name android --gpus all --privileged --device /dev/binder \
      --device /dev/dri/card0 --device /dev/snd android:34-hybrid-arm64 /system/bin/sh -c \
      'mkdir -p /dev/socket /dev/dm-user /mnt/vendor /mnt/product; exec /system/bin/init selinux_setup'

`dumpsys SurfaceFlinger` then says `ANGLE (Apple, Vulkan ... (Virtio-GPU Venus (Apple M3)) ...)`,
and Chrome plays H.264 through `c2.goldfish.h264.decoder`. The image made by `convert.sh` alone
does this; nothing is copied in by hand.

### x86_64 on Linux

The same builds for x86_64 (the SDK's `x86_64-34_r14.zip`, Cuttlefish's `aosp_cf_x86_64_phone`
of build 17174556) make `android:34-hybrid-x86_64` (`convert.sh`, which takes the ABI from the SDK
image's name), and it boots to the home screen on Linux with KVM (`sys.boot_completed` within 90 s
on an AMD laptop), shown by the Linux viewer; touches and keys work. SwiftShader draws it, or with
`--gpus all` the host's GPU: `ANGLE (AMD, Vulkan 1.3.354 (Virtio-GPU Venus (AMD Radeon 880M
Graphics (RADV STRIX1))))`, with bacon-contrib's Venus for x86_64 (`mesa-android/build.sh VERSION
x86_64`; `VENUS_TAR=` gives `convert.sh` a build of one's own until a release is pinned), and Chrome
plays H.264 through `c2.goldfish.h264.decoder` on VA-API (the host needs `libva2`). What it took:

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
  that of permissions), not in `/vendor/bin` and `handheld_core_hardware.xml`: `mkroot.sh` drops
  the APEX and both features wherever they are. Before, `bluetooth_le` stayed without a Bluetooth
  service, GMS's Nearby crashed for ever, and Chrome, which needs GMS's fonts, went with it.
- `minigbm.py` knows the x86_64 library too (`mov ecx, 0x60c0` of `dumb_driver_init`'s NV12, the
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

Left on x86_64: Chrome's sandboxed renderers die and restart now and
then; toybox's `grep -iE` with bytes above 0x7f in its input faults in bionic's regex at random
(x86_64's char is signed, an index goes negative; arm64's is unsigned), Android's own bug.

Left: no external storage (FUSE); devicelockcontroller fails to start; then adbd and the other
`bacon android` commands.

Base image candidates: Waydroid's LineageOS (made for a container, but its composer draws on
Wayland) or Cuttlefish (drm_hwcomposer on virtio-gpu, closer to the above).
