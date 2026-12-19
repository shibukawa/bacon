# Sound

`bacon run --device /dev/snd IMAGE ...` gives the container the default sound devices of Windows,
macOS or the Linux desktop.
It works with the docker CLI too (`docker run --device /dev/snd`, through `bacon serve`).

| `--device` | Playback | Recording |
|---|---|---|
| `/dev/snd`, `/dev/snd/pcmC0D0c` | yes | yes |
| `/dev/snd/pcmC0D0p`, `/dev/snd/controlC0` | yes | no |

Programs reach it in two ways, and the image needs no configuration for either:

- **PulseAudio**: bacon itself is the server (`internal/pulse`), on the socket `/run/bacon/pulse.sock`.
  `PULSE_SERVER` points there unless the container sets it with `-e`. Clients need libpulse 1.0 or
  newer (protocol 23).
- **ALSA**: `/dev/snd/controlC0`, `pcmC0D0p` and `pcmC0D0c` (`internal/kernel/snd*.go`), with up to
  32 streams each way.

Both end in `internal/audio`: in WASAPI shared mode on Windows and in Core Audio on macOS (which needs a
build with cgo, see the [README](../README.md#macos-experimental)), so the system mixes the container with
other programs. On Linux it is a client of the desktop's sound server, PulseAudio or PipeWire (with
pipewire-pulse), over its socket: the one that `PULSE_SERVER` names, or `pulse/native` in
`XDG_RUNTIME_DIR`, or that of WSLg. `bacon serve` has to run as the user of the desktop. Without a
sound server, what containers play is discarded and they record silence, until one starts. A container
without `--device /dev/snd` cannot reach the socket if the Landlock of the kernel can limit connections to sockets, which only recent ones can.

## Limits

- Recording opens the microphone while a program records, and only then. bacon does not ask first (macOS
  asks once whether the terminal may use it, and programs record silence until you allow it): use `/dev/snd/pcmC0D0p` for containers that only need to play.
- The PulseAudio monitor source (`parec -d bacon_output.monitor`) records everything Windows plays, not
  just the container. It counts as recording. On macOS it is silent.
- The ALSA card has no mixer elements, so `amixer` and `alsamixer` show nothing. Use `pactl`, or the
  volume control of the system.
- `ffmpeg -f pulse` ends without waiting for its last fraction of a second, which is then cut off.
  `-f alsa` is not affected.
- MIDI, sequencer and timer devices do not exist.

## Tested

Windows 11 x64, `debian:bookworm`: `paplay`, `parec`, `pactl`, `aplay` and `arecord` (read/write and
mmap, `hw`, `plughw` and `default`), sox, `ffmpeg -f alsa`. On Windows on ARM64 (Snapdragon X2), playing was tried with `aplay`; recording was not.

On Linux, ARM64 with the PulseAudio of WSLg: `paplay`, `aplay` and `parec` in a container with
`BACON_LOCKDOWN=require`; a tone comes back from the monitor source at the same level. With PipeWire 1.4
(`pipewire-pulse`) only the part in `internal/audio` was tried (`TestHostLoopback`), with a virtual sink.
