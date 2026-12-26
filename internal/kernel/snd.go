package kernel

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"time"

	"github.com/shibukawa/bacon/internal/audio"
	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/pulse"
	"github.com/shibukawa/bacon/internal/vfs"
)

// AudioMode says which host audio a container may use.
type AudioMode int

const (
	AudioNone   AudioMode = iota
	AudioOutput           // playback only
	AudioAll              // playback and recording
)

// PulseSocket is where the PulseAudio server listens.
const PulseSocket = "/run/bacon/pulse.sock"

// sndCard is the container's sound card: ALSA card 0 with one PCM device.
// Every open gets a substream of its own, and Windows mixes them.
type sndCard struct {
	k       *Kernel
	mode    AudioMode
	backend audio.Backend
	pulse   *pulse.Server

	mu     sync.Mutex
	open   map[*sndPCM]struct{}
	closed bool
}

const (
	sndMajor      = 116
	sndControl    = 0
	sndPlayback   = 16
	sndCapture    = 24
	sndSubstreams = 32
	sndGroup      = 29 // "audio" in Debian's and Ubuntu's /etc/group

	sndPCMVersion = 2<<16 | 13
	sndCtlVersion = 2<<16 | 7

	sndCards = " 0 [bacon            ]: bacon - " + audio.ShortName + "\n                      " + audio.LongName + "\n"
)

// setupAudio creates /dev/snd.
func (k *Kernel) setupAudio(dev *vfs.Inode) {
	logf := func(f string, a ...any) { k.Unsupported(fmt.Sprintf(f, a...)) }
	// The microphone through hwcamera; playback (and what the host plays)
	// through bacon's own.
	host := &audio.Mic{Backend: &audio.Host{Logf: logf}, Host: k.MicHost, Logf: logf}
	mode := k.Audio
	if mode == AudioAll && len(hostMicrophones(k.MicHost)) == 0 {
		// A host without a microphone: the card has no capture device, as
		// a machine without one.
		logf("audio: the host has no microphone")
		mode = AudioOutput
	}
	k.snd = &sndCard{
		k: k, mode: mode, backend: host, open: map[*sndPCM]struct{}{},
		pulse: &pulse.Server{Backend: host, Record: mode == AudioAll, Hostname: k.Hostname},
	}
	dir := vfs.NewInode(dev.FS, S_IFDIR|0o755)
	dev.SetChild("snd", dir)
	add := func(name string, minor uint32) {
		n := vfs.NewInode(dev.FS, S_IFCHR|0o666)
		n.Rdev = vfs.Mkdev(sndMajor, minor)
		n.GID = sndGroup
		dir.SetChild(name, n)
	}
	add("controlC0", sndControl)
	add("pcmC0D0p", sndPlayback)
	if mode == AudioAll {
		add("pcmC0D0c", sndCapture)
	}
}

// noMicSKU is the vendor SKU of an Android without a microphone, whose
// configuration the image has (androidimg.NoMicSKU): no
// android.hardware.microphone, no built-in microphone in the audio policy.
const noMicSKU = "nomic"

// micBootconfig is Android's bootconfig as the sound card has it: without a
// capture device (a host without a microphone, or a container that may not
// record), Android is a device without a microphone.
func (k *Kernel) micBootconfig(b []byte) []byte {
	if k.snd != nil && k.snd.mode == AudioAll {
		return b
	}
	return withBootParam(b, "androidboot.product.vendor.sku", noMicSKU)
}

// hostMicrophones are the host's microphones, of host (nil: this process's);
// tests replace it.
var hostMicrophones = func(host audio.MicHost) []string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if host == nil {
		host = audio.HostMic{}
	}
	return host.Microphones(ctx)
}

// ServePulse starts the PulseAudio server on PulseSocket, whose directory
// must exist.
func (k *Kernel) ServePulse() error { return k.ServeUnix(PulseSocket, 0o777, k.snd.pulse.Serve) }

// CloseAudio ends all streams. It must run before guest memory goes away.
func (k *Kernel) CloseAudio() {
	c := k.snd
	if c == nil {
		return
	}
	c.pulse.Close()
	c.mu.Lock()
	c.closed = true
	var open []*sndPCM
	for p := range c.open {
		open = append(open, p)
	}
	c.mu.Unlock()
	for _, p := range open {
		p.cfg.Lock()
		p.closeStream()
		p.cfg.Unlock()
	}
}

func (c *sndCard) openDevice(minor uint32) (FileOps, error) {
	switch minor {
	case sndControl:
		return &sndCtl{card: c}, nil
	case sndPlayback, sndCapture:
		capture := minor == sndCapture
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closed || capture && c.mode != AudioAll {
			return nil, ENXIO
		}
		used := uint64(0)
		for p := range c.open {
			if p.capture == capture {
				used |= 1 << p.sub
			}
		}
		for sub := 0; sub < sndSubstreams; sub++ {
			if used&(1<<sub) == 0 {
				p := &sndPCM{card: c, capture: capture, sub: sub}
				c.open[p] = struct{}{}
				return p, nil
			}
		}
		return nil, EAGAIN
	}
	return nil, ENXIO
}

// pcmInfo fills a struct snd_pcm_info.
func (c *sndCard) pcmInfo(b []byte, capture bool, sub int) {
	clear(b)
	le := binary.LittleEndian
	le.PutUint32(b[4:], uint32(sub))
	if capture {
		le.PutUint32(b[8:], 1)
	}
	copy(b[16:79], audio.ShortName)
	copy(b[80:159], audio.SystemName+" default device")
	copy(b[160:191], "subdevice #"+itoa(sub))
	avail := sndSubstreams
	c.mu.Lock()
	for p := range c.open {
		if p.capture == capture {
			avail--
		}
	}
	c.mu.Unlock()
	le.PutUint32(b[200:], sndSubstreams)
	le.PutUint32(b[204:], uint32(avail))
}

// ioctlNr strips the direction and size off an ioctl command, leaving its
// type and number.
func ioctlNr(cmd uint64) uint32 { return uint32(cmd & 0xffff) }

// sndCtl is /dev/snd/controlC0. The card has no mixer elements: streams
// have a volume in PulseAudio and in Windows.
type sndCtl struct {
	fileBase
	card *sndCard
	q    WaitQueue
}

func (c *sndCtl) Queue() *WaitQueue       { return &c.q }
func (c *sndCtl) Readiness(uint32) uint32 { return 0 } // there are no events

func (c *sndCtl) Read(t *Thread, f *File, p []byte) (int, error) {
	if f.NonBlock() {
		return 0, EAGAIN
	}
	t.Block(nil, -1)
	return 0, ERESTARTSYS
}

func (c *sndCtl) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	m, le := t.P.MM, binary.LittleEndian
	putInt := func(v int32) (uint64, error) {
		return 0, m.CopyOut(arg, le.AppendUint32(nil, uint32(v)))
	}
	switch ioctlNr(cmd) {
	case 'U'<<8 | 0x00: // PVERSION
		return putInt(sndCtlVersion)
	case 'U'<<8 | 0x01: // CARD_INFO
		b := make([]byte, 376)
		copy(b[8:23], "bacon")
		copy(b[24:39], "bacon")
		copy(b[40:71], audio.ShortName)
		copy(b[72:151], audio.LongName)
		copy(b[168:247], audio.ShortName)
		return 0, m.CopyOut(arg, b)
	case 'U'<<8 | 0x10: // ELEM_LIST: used and count are 0
		return 0, m.CopyOut(arg+8, make([]byte, 8))
	case 'U'<<8 | 0x11, 'U'<<8 | 0x12, 'U'<<8 | 0x13: // ELEM_INFO, READ, WRITE
		return 0, ENOENT
	case 'U'<<8 | 0x16, 'U'<<8 | 0x32: // SUBSCRIBE_EVENTS, PCM_PREFER_SUBDEVICE
		return 0, nil
	case 'U'<<8 | 0x30: // PCM_NEXT_DEVICE
		var b [4]byte
		if err := m.CopyIn(arg, b[:]); err != nil {
			return 0, EFAULT
		}
		if int32(le.Uint32(b[:])) < 0 {
			return putInt(0)
		}
		return putInt(-1)
	case 'U'<<8 | 0x31: // PCM_INFO
		b := make([]byte, 288)
		if err := m.CopyIn(arg, b); err != nil {
			return 0, EFAULT
		}
		dev, sub, stream := le.Uint32(b), le.Uint32(b[4:]), le.Uint32(b[8:])
		if dev != 0 || stream > 1 || stream == 1 && c.card.mode != AudioAll {
			return 0, ENOENT
		}
		if sub >= sndSubstreams {
			return 0, ENXIO
		}
		c.card.pcmInfo(b, stream == 1, int(sub))
		return 0, m.CopyOut(arg, b)
	case 'U'<<8 | 0x20, 'U'<<8 | 0x40, 'U'<<8 | 0x43: // HWDEP, RAWMIDI, UMP_NEXT_DEVICE
		return putInt(-1)
	case 'U'<<8 | 0xd1: // POWER_STATE
		return putInt(0)
	}
	return 0, ENOTTY
}
