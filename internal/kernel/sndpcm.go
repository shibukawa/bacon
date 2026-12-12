//go:build windows

package kernel

import (
	"encoding/binary"
	"math"
	"sync"
	"time"

	"github.com/shibukawa/tct/internal/audio"
	. "github.com/shibukawa/tct/internal/linux"
	"github.com/shibukawa/tct/internal/mm"
)

// PCM states (SNDRV_PCM_STATE_*).
const (
	pcmOpen     = 0
	pcmSetup    = 1
	pcmPrepared = 2
	pcmRunning  = 3
	pcmXrun     = 4
	pcmDraining = 5
	pcmPaused   = 6
)

// sndPCM is an open PCM substream. Its ring buffer is guest memory, which
// the application may map. Positions count frames since PREPARE.
type sndPCM struct {
	fileBase
	card    *sndCard
	capture bool
	sub     int
	q       WaitQueue

	cfg sync.Mutex // held while the configuration changes; taken before mu

	mu       sync.Mutex
	state    int
	stream   audio.Stream     // nil when open
	ring     *mm.SharedObject // nil when open
	enc      audio.Encoding
	channels int
	rate     int
	frame    int // bytes per frame
	period   uint64
	buffer   uint64 // frames
	boundary uint64
	appl, hw uint64
	taken    uint64 // playback: frames handed to the device, ahead of hw
	tmp      []byte

	tstampMode, tstampType    uint32
	availMin, startAt, stopAt uint64
	availMax                  uint64
	trigger                   time.Duration
}

func (p *sndPCM) Queue() *WaitQueue { return &p.q }

func (p *sndPCM) Release() {
	p.card.mu.Lock()
	delete(p.card.open, p)
	p.card.mu.Unlock()
	p.cfg.Lock()
	p.closeStream()
	p.cfg.Unlock()
}

// closeStream ends the device stream. Called with cfg held.
func (p *sndPCM) closeStream() {
	p.mu.Lock()
	stream, ring := p.stream, p.ring
	p.state, p.stream, p.ring = pcmOpen, nil, nil
	p.mu.Unlock()
	if stream != nil {
		stream.Close() // waits for its callbacks
		ring.Release()
	}
	p.q.Notify()
}

// avail is the number of frames the application can write or read. It can
// exceed the buffer when the stream runs on despite an underrun.
func (p *sndPCM) avail() uint64 {
	if p.capture {
		return p.hw - p.appl
	}
	return uint64(max(int64(p.hw+p.buffer-p.appl), 0))
}

// freewheel reports whether the stream goes on when the application is late.
func (p *sndPCM) freewheel() bool { return p.stopAt > p.buffer }

func (p *sndPCM) now() time.Duration {
	if p.tstampType == 0 {
		return time.Duration(time.Now().UnixNano())
	}
	return monotonicNow()
}

func (p *sndPCM) setState(s int) {
	p.state = s
	p.trigger = p.now()
}

// halt stops the device and discards what it has not played.
func (p *sndPCM) halt(state int) {
	p.stream.Stop()
	p.stream.Flush()
	p.setState(state)
}

// update moves the hardware pointer and notices under- and overruns.
// Called with mu held.
func (p *sndPCM) update() {
	if p.state != pcmRunning && p.state != pcmDraining {
		return
	}
	if !p.capture {
		if hw := p.taken - uint64(p.stream.Queued()); int64(hw-p.hw) > 0 {
			p.hw = hw
		}
		if p.state == pcmDraining {
			if int64(p.hw-p.appl) >= 0 {
				p.halt(pcmSetup)
			}
			return
		}
	}
	a := p.avail()
	p.availMax = max(p.availMax, a)
	if a >= p.stopAt {
		p.halt(pcmXrun)
	}
}

// tick runs after the device made progress.
func (p *sndPCM) tick() {
	p.mu.Lock()
	active := p.state == pcmRunning || p.state == pcmDraining
	p.update()
	p.mu.Unlock()
	if active {
		p.q.Notify()
	}
}

// ringIO copies whole frames between b and the ring at position pos.
func (p *sndPCM) ringIO(b []byte, pos uint64, write bool) {
	frame := uint64(p.frame)
	for len(b) > 0 {
		off := pos % p.buffer
		n := min(uint64(len(b))/frame, p.buffer-off)
		if write {
			p.ring.WriteAt(b[:n*frame], off*frame)
		} else {
			p.ring.ReadAt(b[:n*frame], off*frame)
		}
		b = b[n*frame:]
		pos += n
	}
}

func (p *sndPCM) scratch(n int) []byte {
	if cap(p.tmp) < n {
		p.tmp = make([]byte, n)
	}
	return p.tmp[:n]
}

// pull hands sound to the device (audio.Player).
func (p *sndPCM) pull(dst []float32) int {
	if p.state != pcmRunning && p.state != pcmDraining {
		return 0
	}
	want := len(dst) / p.channels
	if have := int64(p.appl - p.taken); have > 0 {
		n := int(min(int64(want), have))
		b := p.scratch(n * p.frame)
		p.ringIO(b, p.taken, false)
		p.enc.Decode(dst[:n*p.channels], b)
		p.taken += uint64(n)
		return n
	}
	if n := p.rate / 100; p.state == pcmRunning && p.freewheel() && n <= want && p.stream.Queued() < n {
		clear(dst[:n*p.channels])
		p.taken += uint64(n)
		return n
	}
	return 0
}

// push takes sound from the device (audio.Recorder).
func (p *sndPCM) push(src []float32) {
	for len(src) > 0 && p.state == pcmRunning {
		n := min(len(src)/p.channels, int(p.period))
		b := p.scratch(n * p.frame)
		p.enc.Encode(b, src[:n*p.channels])
		p.ringIO(b, p.hw, true)
		p.hw += uint64(n)
		src = src[n*p.channels:]
		p.update()
	}
}

func (p *sndPCM) Readiness(mask uint32) uint32 {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.update()
	ready := uint32(POLLOUT | POLLWRNORM)
	if p.capture {
		ready = POLLIN | POLLRDNORM
	}
	switch p.state {
	case pcmPrepared, pcmRunning, pcmPaused:
		if p.avail() >= max(p.availMin, 1) {
			return ready & mask
		}
		return 0
	case pcmDraining:
		return 0
	}
	return ready&mask | POLLERR
}

// start runs a prepared stream. Called with mu held.
func (p *sndPCM) start() error {
	if p.state != pcmPrepared {
		return EBADFD
	}
	if !p.capture && !p.freewheel() && p.avail() >= p.buffer {
		return EPIPE
	}
	p.setState(pcmRunning)
	p.stream.Start()
	return nil
}

// transfer moves frames between the application and the ring, waiting as
// needed, and returns how many it moved. move copies a piece from or to the
// application; off is the piece's position in frames.
func (p *sndPCM) transfer(t *Thread, f *File, frames uint64, move func(b []byte, off uint64) error) (uint64, error) {
	ch := make(chan struct{}, 1)
	p.q.Subscribe(ch)
	defer p.q.Unsubscribe(ch)
	done := uint64(0)
	fail := func(err error) (uint64, error) {
		if done > 0 {
			return done, nil
		}
		return 0, err
	}
	for done < frames {
		p.mu.Lock()
		p.update()
		var err error
		switch p.state {
		case pcmPrepared:
			if p.capture && frames >= p.startAt {
				err = p.start()
			}
		case pcmRunning, pcmPaused:
		case pcmXrun:
			err = EPIPE
		default:
			err = EBADFD
		}
		if err != nil {
			p.mu.Unlock()
			return fail(err)
		}
		n := min(p.avail(), frames-done, p.buffer, uint64(64<<10/p.frame))
		if n == 0 {
			p.mu.Unlock()
			if f.NonBlock() {
				return fail(EAGAIN)
			}
			if err := t.Block(ch, -1); err == EINTR {
				return fail(ERESTARTSYS)
			}
			continue
		}
		b := p.scratch(int(n) * p.frame)
		if p.capture {
			p.ringIO(b, p.appl, false)
			err = move(b, done)
		} else if err = move(b, done); err == nil {
			p.ringIO(b, p.appl, true)
		}
		if err == nil {
			p.appl += n
			done += n
			if p.state == pcmPrepared && !p.capture && p.appl-p.hw >= p.startAt {
				p.start()
			}
		}
		p.mu.Unlock()
		if err != nil {
			return fail(EFAULT)
		}
	}
	return done, nil
}

func (p *sndPCM) byteIO(t *Thread, f *File, b []byte, capture bool) (int, error) {
	p.mu.Lock()
	frame, state := p.frame, p.state
	p.mu.Unlock()
	if state == pcmOpen {
		return 0, EBADFD
	}
	if p.capture != capture || len(b)%frame != 0 {
		return 0, EINVAL
	}
	n, err := p.transfer(t, f, uint64(len(b)/frame), func(piece []byte, off uint64) error {
		if capture {
			copy(b[off*uint64(frame):], piece)
		} else {
			copy(piece, b[off*uint64(frame):])
		}
		return nil
	})
	return int(n) * frame, err
}

func (p *sndPCM) Read(t *Thread, f *File, b []byte) (int, error)  { return p.byteIO(t, f, b, true) }
func (p *sndPCM) Write(t *Thread, f *File, b []byte) (int, error) { return p.byteIO(t, f, b, false) }

// Mmap maps the ring. The status and control pages cannot be mapped, so
// alsa-lib uses SYNC_PTR instead.
func (p *sndPCM) Mmap(off, length uint64) (*mm.SharedObject, uint64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if off >= 0x80000000 {
		return nil, 0, ENXIO
	}
	if p.ring == nil {
		return nil, 0, EBADFD
	}
	if off+length > (p.buffer*uint64(p.frame)+4095)&^4095 {
		return nil, 0, EINVAL
	}
	return p.ring, off, nil
}

// setParams is SNDRV_PCM_IOCTL_HW_PARAMS.
func (p *sndPCM) setParams(hp *hwParams) error {
	p.cfg.Lock()
	defer p.cfg.Unlock()
	p.mu.Lock()
	state := p.state
	p.mu.Unlock()
	if state != pcmOpen && state != pcmSetup && state != pcmPrepared {
		return EBADFD
	}
	if err := hp.refine(); err != nil {
		return err
	}
	if err := hp.choose(); err != nil {
		return err
	}
	p.closeStream()
	p.card.mu.Lock()
	closed := p.card.closed
	p.card.mu.Unlock()
	if closed {
		return ENXIO
	}
	p.mu.Lock()
	p.enc = sndFormats[hp.format()]
	p.channels = int(hp.intervals[hwChannels].value())
	p.rate = int(hp.intervals[hwRate].value())
	p.frame = p.channels * p.enc.Size()
	p.period = uint64(hp.intervals[hwPeriodSize].value())
	p.buffer = uint64(hp.intervals[hwBufferSize].value())
	p.boundary = p.buffer
	for p.boundary*2 <= math.MaxInt64-p.buffer {
		p.boundary *= 2
	}
	p.tstampMode = 0
	p.availMin, p.startAt, p.stopAt = p.period, 1, p.buffer
	p.appl, p.hw, p.taken, p.availMax = 0, 0, 0, 0
	p.mu.Unlock()

	ring := mm.NewSharedObject(p.card.k.M.Mem, nil)
	fill := make([]byte, p.buffer*uint64(p.frame))
	p.enc.Silence(fill)
	if err := ring.WriteAt(fill, 0); err != nil {
		ring.Release()
		return ENOMEM
	}
	var stream audio.Stream
	format := audio.Format{Rate: p.rate, Channels: p.channels, Layout: alsaLayout(p.channels)}
	if p.capture {
		stream = p.card.backend.Record(audio.Recorder{Format: format, Lock: &p.mu, Push: p.push, Tick: p.tick})
	} else {
		stream = p.card.backend.Play(audio.Player{Format: format, Lock: &p.mu, Pull: p.pull, Tick: p.tick})
	}
	p.mu.Lock()
	p.stream, p.ring = stream, ring
	p.setState(pcmSetup)
	p.mu.Unlock()
	return nil
}

// setSoftware is SNDRV_PCM_IOCTL_SW_PARAMS on a struct snd_pcm_sw_params.
func (p *sndPCM) setSoftware(b []byte) error {
	le := binary.LittleEndian
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state == pcmOpen {
		return EBADFD
	}
	if le.Uint32(b) > 1 || le.Uint64(b[16:]) == 0 {
		return EINVAL
	}
	p.tstampMode = le.Uint32(b)
	p.availMin = le.Uint64(b[16:])
	p.startAt = le.Uint64(b[32:])
	p.stopAt = le.Uint64(b[40:])
	if le.Uint32(b[72:]) >= 2<<16|12 {
		p.tstampType = le.Uint32(b[76:])
	}
	le.PutUint64(b[64:], p.boundary)
	return nil
}

func putTimespec(b []byte, d time.Duration) {
	binary.LittleEndian.PutUint64(b, uint64(d/time.Second))
	binary.LittleEndian.PutUint64(b[8:], uint64(d%time.Second))
}

// delay is how many frames lie between the application and the speaker or
// microphone.
func (p *sndPCM) delay() int64 {
	if p.capture {
		return int64(p.hw-p.appl) + int64(p.stream.Latency())
	}
	return int64(p.appl-p.hw) + int64(p.stream.Latency())
}

// status returns a struct snd_pcm_status.
func (p *sndPCM) status() []byte {
	b := make([]byte, 152)
	le := binary.LittleEndian
	p.update()
	le.PutUint32(b, uint32(p.state))
	if p.state == pcmOpen {
		return b
	}
	a := p.avail()
	putTimespec(b[8:], p.trigger)
	putTimespec(b[24:], p.now())
	le.PutUint64(b[40:], p.appl)
	le.PutUint64(b[48:], p.hw)
	le.PutUint64(b[56:], uint64(p.delay()))
	le.PutUint64(b[64:], a)
	le.PutUint64(b[72:], max(p.availMax, a))
	le.PutUint32(b[88:], uint32(p.state))
	p.availMax = 0
	return b
}

// hwsync is SNDRV_PCM_IOCTL_HWSYNC. Called with mu held.
func (p *sndPCM) hwsync() error {
	p.update()
	switch p.state {
	case pcmPrepared, pcmRunning, pcmPaused, pcmDraining:
		return nil
	case pcmXrun:
		return EPIPE
	}
	return EBADFD
}

// syncPtr is SNDRV_PCM_IOCTL_SYNC_PTR: it stands in for the mapped status
// and control pages.
func (p *sndPCM) syncPtr(t *Thread, arg uint64) error {
	const (
		syncFirst = 1
		keepAppl  = 2
		keepAvail = 4
	)
	b := make([]byte, 136)
	if err := t.P.MM.CopyIn(arg, b); err != nil {
		return EFAULT
	}
	le := binary.LittleEndian
	flags := le.Uint32(b)
	status, control := b[8:72], b[72:]
	p.mu.Lock()
	// alsa-lib also uses this on a device without parameters yet.
	if flags&syncFirst != 0 {
		if err := p.hwsync(); err != nil {
			p.mu.Unlock()
			return err
		}
	}
	if flags&keepAppl == 0 {
		p.appl = le.Uint64(control)
		if !p.capture && !p.freewheel() && int64(p.taken-p.appl) > 0 {
			p.appl = p.taken // what the device has cannot be taken back
		}
	}
	if flags&keepAvail == 0 {
		p.availMin = le.Uint64(control[8:])
	}
	clear(status)
	le.PutUint32(status, uint32(p.state))
	le.PutUint64(status[8:], p.hw)
	if p.tstampMode != 0 {
		putTimespec(status[16:], p.now())
	}
	le.PutUint32(status[32:], uint32(p.state))
	le.PutUint64(control, p.appl)
	le.PutUint64(control[8:], p.availMin)
	p.mu.Unlock()
	return t.P.MM.CopyOut(arg, b)
}

func (p *sndPCM) drain(t *Thread, f *File) error {
	ch := make(chan struct{}, 1)
	p.q.Subscribe(ch)
	defer p.q.Unsubscribe(ch)
	p.mu.Lock()
	defer p.mu.Unlock()
	switch p.state {
	case pcmOpen:
		return EBADFD
	case pcmSetup:
		return nil
	case pcmDraining:
	case pcmXrun:
		p.setState(pcmSetup)
		return nil
	default:
		if p.capture || p.appl == p.hw {
			p.halt(pcmSetup)
			return nil
		}
		p.state = pcmDraining
		p.stream.Start()
	}
	for p.state == pcmDraining {
		if f.NonBlock() {
			return EAGAIN
		}
		p.mu.Unlock()
		err := t.Block(ch, -1)
		p.mu.Lock()
		if err == EINTR {
			return ERESTARTSYS
		}
		p.update()
	}
	return nil
}

func (p *sndPCM) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	if cmd>>8&0xff != 'A' {
		return 0, ENOTTY
	}
	m, le := t.P.MM, binary.LittleEndian
	nr := cmd & 0xff
	// Read the argument: the commands below need at most this much.
	var in []byte
	size := map[uint64]int{
		0x03: 4, 0x10: hwParamsSize, 0x11: hwParamsSize, 0x13: 136, 0x32: 24,
		0x45: 4, 0x46: 8, 0x49: 8, 0x50: 24, 0x51: 24,
	}[nr]
	if size > 0 {
		in = make([]byte, size)
		if err := m.CopyIn(arg, in); err != nil {
			return 0, EFAULT
		}
	}

	switch nr {
	case 0x00: // PVERSION
		return 0, m.CopyOut(arg, le.AppendUint32(nil, sndPCMVersion))
	case 0x01: // INFO
		b := make([]byte, 288)
		p.card.pcmInfo(b, p.capture, p.sub)
		return 0, m.CopyOut(arg, b)
	case 0x02, 0x04: // TSTAMP, USER_PVERSION
		return 0, nil
	case 0x10, 0x11: // HW_REFINE, HW_PARAMS
		hp := parseHwParams(in)
		err := error(nil)
		if nr == 0x10 {
			err = hp.refine()
		} else {
			err = p.setParams(hp)
		}
		if err != nil {
			return 0, err
		}
		hp.store(in)
		return 0, m.CopyOut(arg, in)
	case 0x12: // HW_FREE
		p.cfg.Lock()
		defer p.cfg.Unlock()
		p.mu.Lock()
		state := p.state
		p.mu.Unlock()
		if state != pcmSetup && state != pcmPrepared {
			return 0, EBADFD
		}
		p.closeStream()
		return 0, nil
	case 0x13: // SW_PARAMS
		if err := p.setSoftware(in); err != nil {
			return 0, err
		}
		return 0, m.CopyOut(arg, in)
	case 0x23: // SYNC_PTR
		return 0, p.syncPtr(t, arg)
	case 0x44: // DRAIN
		return 0, p.drain(t, f)
	case 0x50, 0x51: // WRITEI_FRAMES, READI_FRAMES
		if p.capture != (nr == 0x51) {
			return 0, EINVAL
		}
		buf := le.Uint64(in[8:])
		n, err := p.transfer(t, f, le.Uint64(in[16:]), func(b []byte, off uint64) error {
			at := buf + off*uint64(p.frame)
			if p.capture {
				return m.CopyOut(at, b)
			}
			return m.CopyIn(at, b)
		})
		if err != nil {
			return 0, err
		}
		return 0, m.CopyOut(arg, le.AppendUint64(nil, n))
	case 0x60, 0x61: // LINK, UNLINK
		return 0, EOPNOTSUPP
	}
	out, err := p.control(nr, in)
	if err != nil || out == nil {
		return 0, err
	}
	return 0, m.CopyOut(arg, out)
}

// control handles the commands that only concern the stream's state. It
// returns what to store at the argument, if anything.
func (p *sndPCM) control(nr uint64, in []byte) ([]byte, error) {
	le := binary.LittleEndian
	p.mu.Lock()
	defer p.mu.Unlock()
	switch nr {
	case 0x03: // TTSTAMP
		if le.Uint32(in) > 2 {
			return nil, EINVAL
		}
		p.tstampType = le.Uint32(in)
		return nil, nil
	case 0x20, 0x24: // STATUS, STATUS_EXT
		return p.status(), nil
	}
	if p.state == pcmOpen {
		return nil, EBADFD
	}
	switch nr {
	case 0x21: // DELAY
		if err := p.hwsync(); err != nil {
			return nil, err
		}
		return le.AppendUint64(nil, uint64(p.delay())), nil
	case 0x22: // HWSYNC
		return nil, p.hwsync()
	case 0x32: // CHANNEL_INFO
		c := le.Uint32(in)
		if c >= uint32(p.channels) {
			return nil, EINVAL
		}
		out := le.AppendUint32(make([]byte, 0, 24), c)
		out = append(out, make([]byte, 12)...)
		out = le.AppendUint32(out, c*uint32(p.enc.Size()*8))
		return le.AppendUint32(out, uint32(p.frame*8)), nil
	case 0x40: // PREPARE
		if p.state == pcmRunning || p.state == pcmDraining {
			return nil, EBUSY
		}
		p.halt(pcmPrepared)
		p.appl, p.hw, p.taken, p.availMax = 0, 0, 0, 0
		return nil, nil
	case 0x41: // RESET
		if err := p.hwsync(); err != nil {
			return nil, err
		}
		p.stream.Flush()
		p.appl, p.taken = p.hw, p.hw
		return nil, nil
	case 0x42: // START
		return nil, p.start()
	case 0x43: // DROP
		p.halt(pcmSetup)
		p.q.Notify()
		return nil, nil
	case 0x45: // PAUSE
		on := le.Uint32(in) != 0
		p.update()
		switch {
		case on && p.state == pcmRunning:
			p.stream.Stop()
			p.setState(pcmPaused)
		case !on && p.state == pcmPaused:
			p.setState(pcmRunning)
			p.stream.Start()
		default:
			return nil, EBADFD
		}
		return nil, nil
	case 0x46, 0x49: // REWIND, FORWARD
		if err := p.hwsync(); err != nil {
			return nil, err
		}
		n := le.Uint64(in)
		if nr == 0x49 {
			n = min(n, p.avail())
			p.appl += n
		} else {
			room := int64(p.appl - p.taken)
			if p.capture {
				room = int64(min(p.buffer-min(p.avail(), p.buffer), p.appl))
			}
			n = min(n, uint64(max(room, 0)))
			p.appl -= n
		}
		return le.AppendUint64(nil, n), nil
	case 0x48: // XRUN
		p.halt(pcmXrun)
		p.q.Notify()
		return nil, nil
	case 0x52, 0x53: // WRITEN_FRAMES, READN_FRAMES
		return nil, EINVAL
	}
	return nil, ENOTTY
}
