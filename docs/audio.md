# Sound

`bacon run --device /dev/snd IMAGE ...` gives the container the Windows default sound devices.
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

Both end in WASAPI shared mode (`internal/audio`), so Windows mixes the container with other programs.

## Limits

- Recording opens the Windows microphone while a program records, and only then. bacon does not ask
  first: use `/dev/snd/pcmC0D0p` for containers that only need to play.
- The PulseAudio monitor source (`parec -d bacon_output.monitor`) records everything Windows plays, not
  just the container. It counts as recording.
- The ALSA card has no mixer elements, so `amixer` and `alsamixer` show nothing. Use `pactl`, or the
  volume control of Windows.
- `ffmpeg -f pulse` ends without waiting for its last fraction of a second, which is then cut off.
  `-f alsa` is not affected.
- MIDI, sequencer and timer devices do not exist.

## Tested

Windows 11 x64, `debian:bookworm`: `paplay`, `parec`, `pactl`, `aplay` and `arecord` (read/write and
mmap, `hw`, `plughw` and `default`), sox, `ffmpeg -f alsa`. ARM64 builds but has not been tried.
