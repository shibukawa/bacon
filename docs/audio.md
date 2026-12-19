# Sound

`bacon run --device /dev/snd IMAGE ...` gives the container the host's default sound devices.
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

Both end in the host's sound system (`internal/audio`), which mixes the container with other
programs and converts rates and channel layouts:

| Host | Playback | Microphone | What the host plays (monitor source) |
|---|---|---|---|
| Windows | WASAPI shared mode | WASAPI | WASAPI loopback |
| macOS | Core Audio (default output unit) | Core Audio (input queue) | Core Audio process tap, macOS 14.2 or later |
| Linux | discarded | silence | silence |

Each stream follows the default device as it changes. While there is no device, or the host does
not allow recording, a stream runs on a clock of its own: playback is discarded and recording gives
silence, in real time, so programs do not hang.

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
- A build without cgo (`CGO_ENABLED=0`) has no Core Audio: it behaves as on Linux.

## Linux

There is no host sound yet: what containers play is discarded and they record silence, in real
time. `/dev/snd` and the PulseAudio socket exist, so programs that need a sound card still run.

## Limits

- Recording opens the microphone while a program records, and only then. On Windows, bacon does not
  ask first; macOS asks the user once. Use `/dev/snd/pcmC0D0p` for containers that only need to play.
- The PulseAudio monitor source (`parec -d bacon_output.monitor`) records everything the host plays,
  not just the container. It counts as recording.
- The ALSA card has no mixer elements, so `amixer` and `alsamixer` show nothing. Use `pactl`, or the
  volume control of the host.
- `ffmpeg -f pulse` ends without waiting for its last fraction of a second, which is then cut off.
  `-f alsa` is not affected.
- MIDI, sequencer and timer devices do not exist.

## Tested

Windows 11 x64, `debian:bookworm`: `paplay`, `parec`, `pactl`, `aplay` and `arecord` (read/write and
mmap, `hw`, `plughw` and `default`), sox, `ffmpeg -f alsa`. ARM64 builds but has not been tried.

macOS 27.2 on an M1: `TestHostPlay` and `TestHostRecord` (`BACON_TEST_AUDIO=1`), and `pactl`,
`parec` from the microphone and from the monitor source in `alpine` (also confined,
`BACON_LOCKDOWN=require`). The process tap was created and macOS asked for the permission; while
the question was open, the monitor source gave silence in real time (`TestHostLoopback`). That it
hears what plays once allowed is checked by `TestHostLoopback` too, but was not run with the
permission given.
