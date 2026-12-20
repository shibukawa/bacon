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

Both end in `internal/audio`: in WASAPI shared mode on Windows and in Core Audio on macOS (through
`libbacon-audio.dylib` of bacon-contrib, beside bacon's `bin/`; see the [README](../README.md#macos-experimental)), so the system mixes the container with
other programs. On Linux it is a client of the desktop's sound server, PulseAudio or PipeWire (with
pipewire-pulse), over its socket: the one that `PULSE_SERVER` names, or `pulse/native` in
`XDG_RUNTIME_DIR`, or that of WSLg. `bacon serve` has to run as the user of the desktop. Without a
sound server, what containers play is discarded and they record silence, until one starts. A container
without `--device /dev/snd` cannot reach the socket if the Landlock of the kernel can limit connections to sockets, which only recent ones can.

## macOS

- Recording asks for permissions that macOS gives to an app, the one *responsible* for bacon: the
  terminal that ran `bacon serve` (or `bacon run`, which starts it), bacon.app when the app started
  it, or bacon itself when `bacon service` (launchd) did. bacon carries the reasons to show
  (`NSMicrophoneUsageDescription`, `NSAudioCaptureUsageDescription`) in its own binary
  (`internal/audio/Info.plist`) and in bacon.app's `Info.plist`.
- **Microphone**: macOS asks the first time a container records. Until the question is answered,
  and if it is denied, the container records silence; System Settings > Privacy & Security >
  Microphone changes the answer.
- **What the host plays** (`parec -d bacon_output.monitor`): a process tap of all processes
  (`CATapDescription`, `AudioHardwareCreateProcessTap`) in a private aggregate device, which bacon
  records like a microphone. It needs "Screen & System Audio Recording" (System audio recording
  only) in System Settings > Privacy & Security. bacon asks for it the first time and records
  silence until it is answered. macOS has no public way to ask whether it is given, so bacon uses
  TCC's `TCCAccessPreflight` if it can find it; without it a denied tap simply gives zeros, and
  bacon notes that after 5 seconds of nothing but silence. Before macOS 14.2 it records silence.
  These notes, and why a device cannot be used, are printed by `bacon run --strace` (as
  `bacon: unsupported: audio ...`).
- Without `libbacon-audio.dylib` (in `lib/` beside bacon's `bin/`, or at `BACON_AUDIO_LIB`) there is
  no Core Audio: what containers play is discarded and they record silence. The installers have it.

## Limits

- Recording opens the microphone while a program records, and only then. bacon does not ask first (macOS
  asks once whether the terminal may use it, and programs record silence until you allow it): use `/dev/snd/pcmC0D0p` for containers that only need to play.
- The PulseAudio monitor source (`parec -d bacon_output.monitor`) records everything the host plays, not
  just the container. It counts as recording. On macOS it needs 14.2 or later (above).
- The ALSA card has no mixer elements, so `amixer` and `alsamixer` show nothing. Use `pactl`, or the
  volume control of the system.
- `ffmpeg -f pulse` ends without waiting for its last fraction of a second, which is then cut off.
  `-f alsa` is not affected.
- MIDI, sequencer and timer devices do not exist.

## Tested

Windows 11 x64, `debian:bookworm`: `paplay`, `parec`, `pactl`, `aplay` and `arecord` (read/write and
mmap, `hw`, `plughw` and `default`), sox, `ffmpeg -f alsa`. On Windows on ARM64 (Snapdragon X2), playing was tried with `aplay`; recording was not.

On Linux, ARM64 with the PulseAudio of WSLg: `paplay`, `aplay` and `parec` in a container with
`BACON_LOCKDOWN=require`; a tone comes back from the monitor source at the same level. x64 with PipeWire
1.4 (`pipewire-pulse`, Ubuntu 26.10), `debian:trixie-slim`: `paplay`, `pacat` from standard input,
`ffmpeg -f pulse`, `parecord -d bacon_output.monitor` and `pactl`, with KVM and with systrap.

PipeWire keeps back the end of a stream that is less than one of its periods until more comes, so
bacon drains its stream on the host whenever the container has nothing more for it; without that,
`paplay` and `pacat` waited for their drain and failed after 30 s ("Failed to drain stream:
Timeout"). `TestPulseTail` plays against a fake server that does the same.

Without `--device /dev/snd`, the connection is refused.

macOS 27.2 on an M1: `TestHostPlay` and `TestHostRecord` (`BACON_TEST_AUDIO=1`), and `pactl`,
`parec` from the microphone and from the monitor source in `alpine` (also confined,
`BACON_LOCKDOWN=require`). The process tap was created and macOS asked for the permission; while
the question was open, the monitor source gave silence in real time (`TestHostLoopback`). That it
hears what plays once allowed is checked by `TestHostLoopback` too, but was not run with the
permission given.
