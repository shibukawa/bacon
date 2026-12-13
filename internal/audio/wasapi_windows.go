package audio

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// Host is the Windows audio system (WASAPI, shared mode). Every stream has a
// thread of its own, follows the default device and falls back to a silent
// clock while there is none.
type Host struct {
	// Logf reports why a device cannot be used. Optional.
	Logf func(format string, args ...any)
}

// SystemName names the host's audio devices ("Windows output"); ShortName
// and LongName name its audio system in /proc/asound/cards.
const (
	SystemName = "Windows"
	ShortName  = "Windows audio"
	LongName   = "Windows audio (WASAPI)"
)

var (
	ole32            = syscall.NewLazyDLL("ole32.dll")
	procCoInitialize = ole32.NewProc("CoInitializeEx")
	procCoUninit     = ole32.NewProc("CoUninitialize")
	procCoCreate     = ole32.NewProc("CoCreateInstance")
	procCoTaskFree   = ole32.NewProc("CoTaskMemFree")
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procCreateEvent  = kernel32.NewProc("CreateEventW")
	procSetEvent     = kernel32.NewProc("SetEvent")
	avrt             = syscall.NewLazyDLL("avrt.dll")
	procAvSet        = avrt.NewProc("AvSetMmThreadCharacteristicsW")
	procAvRevert     = avrt.NewProc("AvRevertMmThreadCharacteristics")
)

var (
	clsidEnumerator  = syscall.GUID{Data1: 0xBCDE0395, Data2: 0xE52F, Data3: 0x467C, Data4: [8]byte{0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E}}
	iidEnumerator    = syscall.GUID{Data1: 0xA95664D2, Data2: 0x9614, Data3: 0x4F35, Data4: [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6}}
	iidAudioClient   = syscall.GUID{Data1: 0x1CB9AD4C, Data2: 0xDBFA, Data3: 0x4C32, Data4: [8]byte{0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2}}
	iidRenderClient  = syscall.GUID{Data1: 0xF294ACFC, Data2: 0x3146, Data3: 0x4483, Data4: [8]byte{0xA7, 0xBF, 0xAD, 0xDC, 0xA7, 0xC2, 0x60, 0xE2}}
	iidCaptureClient = syscall.GUID{Data1: 0xC8ADBD64, Data2: 0xE71E, Data3: 0x48A0, Data4: [8]byte{0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17}}
	subtypeFloat     = syscall.GUID{Data1: 3, Data2: 0, Data3: 0x10, Data4: [8]byte{0x80, 0, 0, 0xAA, 0, 0x38, 0x9B, 0x71}}
)

const (
	flagLoopback    = 0x00020000
	flagEvent       = 0x00040000
	flagQuality     = 0x08000000
	flagAutoConvert = 0x80000000

	bufferFlagSilent = 2

	errDeviceInvalidated = 0x88890004
	errServiceNotRunning = 0x88890010
	errResources         = 0x88890026
)

type hresult uint32

func (h hresult) Error() string { return fmt.Sprintf("HRESULT %#08x", uint32(h)) }

func hr(r uintptr) error {
	if int32(r) < 0 {
		return hresult(r)
	}
	return nil
}

// com is a COM interface pointer.
type com struct{ p unsafe.Pointer }

func (c com) call(method int, args ...uintptr) uintptr {
	vtbl := *(*unsafe.Pointer)(c.p)
	fn := *(*uintptr)(unsafe.Add(vtbl, uintptr(method)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, append([]uintptr{uintptr(c.p)}, args...)...)
	return r
}

func (c *com) release() {
	if c.p != nil {
		c.call(2)
		c.p = nil
	}
}

func (c *com) out() uintptr { return uintptr(unsafe.Pointer(&c.p)) }

func ptr[T any](p *T) uintptr { return uintptr(unsafe.Pointer(p)) }

type waveFormat struct { // WAVEFORMATEXTENSIBLE, packed layout
	b [40]byte
}

func newWaveFormat(rate, channels int, mask uint32) *waveFormat {
	w := &waveFormat{}
	put16 := func(o int, v uint16) { w.b[o], w.b[o+1] = byte(v), byte(v>>8) }
	put32 := func(o int, v uint32) { put16(o, uint16(v)); put16(o+2, uint16(v>>16)) }
	put16(0, 3) // WAVE_FORMAT_IEEE_FLOAT
	put16(2, uint16(channels))
	put32(4, uint32(rate))
	put32(8, uint32(rate*channels*4))
	put16(12, uint16(channels*4))
	put16(14, 32)
	if channels > 2 {
		put16(0, 0xfffe) // WAVE_FORMAT_EXTENSIBLE
		put16(16, 22)
		put16(18, 32)
		put32(20, mask)
		*(*syscall.GUID)(unsafe.Pointer(&w.b[24])) = subtypeFloat
	}
	return w
}

// bufferTime is how much sound is handed to Windows ahead of time. The device
// asks for more every 10 ms.
const bufferTime = 40 * time.Millisecond

// reopenCheck is how often a stream looks for a new default device.
const reopenCheck = time.Second

type stream struct {
	host     *Host
	format   Format
	lock     sync.Locker
	capture  bool
	loopback bool
	pull     func([]float32) int
	push     func([]float32)
	tick     func()

	mask uint32
	perm []int // nil if the channel order needs no change

	event uintptr
	quit  atomic.Bool
	done  chan struct{}

	// Guarded by lock.
	running   bool
	flush     bool
	queued    int // frames in the device at updated
	updated   time.Time
	latency   int
	lastError string
}

func (h *Host) Play(p Player) Stream {
	s := &stream{host: h, format: p.Format, lock: p.Lock, pull: p.Pull, tick: p.Tick}
	return s.open()
}

func (h *Host) Record(r Recorder) Stream {
	s := &stream{host: h, format: r.Format, lock: r.Lock, push: r.Push, tick: r.Tick, capture: true, loopback: r.Loopback}
	return s.open()
}

func (s *stream) open() Stream {
	s.mask, s.perm = s.format.order()
	if identity(s.perm) {
		s.perm = nil
	} else if s.capture {
		s.perm = inverse(s.perm)
	}
	s.event, _, _ = procCreateEvent.Call(0, 0, 0, 0)
	s.done = make(chan struct{})
	go s.run()
	return s
}

func (s *stream) kick() { procSetEvent.Call(s.event) }

func (s *stream) Start() {
	if !s.running {
		s.running = true
		s.updated = time.Now()
		s.kick()
	}
}

func (s *stream) Stop() {
	if s.running {
		s.queued = s.Queued()
		s.running = false
		s.kick()
	}
}

func (s *stream) Flush() {
	s.flush = true
	s.queued = 0
	s.kick()
}

func (s *stream) Latency() int { return s.latency }

// Queued estimates the position between two device periods.
func (s *stream) Queued() int {
	if !s.running || s.queued == 0 {
		return s.queued
	}
	played := min(time.Since(s.updated), 10*time.Millisecond)
	return max(s.queued-int(played*time.Duration(s.format.Rate)/time.Second), 1)
}

func (s *stream) Close() {
	s.quit.Store(true)
	s.kick()
	<-s.done
	syscall.CloseHandle(syscall.Handle(s.event))
}

func (s *stream) setQueued(n int) { s.queued, s.updated = n, time.Now() }

// run is the stream's thread: it uses the default device until that fails or
// changes, and the silent clock while there is none.
func (s *stream) run() {
	defer close(s.done)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if r, _, _ := procCoInitialize.Call(0, 0); int32(r) >= 0 {
		defer procCoUninit.Call()
	}
	if procAvSet.Find() == nil {
		var index uint32
		name, _ := syscall.UTF16PtrFromString("Pro Audio")
		if h, _, _ := procAvSet.Call(ptr(name), ptr(&index)); h != 0 {
			defer procAvRevert.Call(h)
		}
	}
	for !s.quit.Load() {
		d, err := s.openDevice()
		if err != nil {
			s.report(err)
			s.silentClock()
			continue
		}
		err = d.run()
		d.close()
		s.lock.Lock()
		s.setQueued(0)
		s.lock.Unlock()
		if err != nil {
			s.report(err)
		}
	}
}

// report logs an error once until a different one occurs.
func (s *stream) report(err error) {
	if h, ok := err.(hresult); ok && h == errDeviceInvalidated {
		return // the device went away; the next one takes over
	}
	if msg := err.Error(); msg != s.lastError && s.host.Logf != nil {
		s.lastError = msg
		kind := "output"
		if s.capture {
			kind = "input"
		}
		s.host.Logf("audio %s: %s", kind, msg)
	}
}

type device struct {
	s          *stream
	enum       com
	client     com
	service    com // IAudioRenderClient or IAudioCaptureClient
	id         string
	frames     int
	started    bool
	buf        []float32
	recordedAt time.Time // silence for an idle loopback starts here
}

func (s *stream) openDevice() (_ *device, err error) {
	d := &device{s: s}
	defer func() {
		if err != nil {
			d.close()
		}
	}()
	const clsctxAll = 0x17
	r, _, _ := procCoCreate.Call(ptr(&clsidEnumerator), 0, clsctxAll, ptr(&iidEnumerator), d.enum.out())
	if err := hr(r); err != nil {
		return nil, err
	}
	dev, id, err := d.defaultDevice()
	if err != nil {
		return nil, fmt.Errorf("no default device: %w", err)
	}
	defer dev.release()
	d.id = id
	if err := hr(dev.call(3, ptr(&iidAudioClient), clsctxAll, 0, d.client.out())); err != nil {
		return nil, fmt.Errorf("cannot open the device: %w", err)
	}
	flags := uintptr(flagEvent | flagAutoConvert | flagQuality)
	if s.loopback {
		flags |= flagLoopback
	}
	wf := newWaveFormat(s.format.Rate, s.format.Channels, s.mask)
	if err := hr(d.client.call(3, 0, flags, uintptr(bufferTime/100), 0, ptr(wf), 0)); err != nil {
		if uint32(err.(hresult)) == 0x80070005 {
			return nil, fmt.Errorf("Windows denies access to the device (Settings > Privacy & security > Microphone)")
		}
		return nil, fmt.Errorf("cannot open a %d Hz, %d channel stream: %w", s.format.Rate, s.format.Channels, err)
	}
	var n uint32
	if err := hr(d.client.call(4, ptr(&n))); err != nil {
		return nil, err
	}
	d.frames = int(n)
	var lat int64
	d.client.call(5, ptr(&lat))
	if err := hr(d.client.call(13, s.event)); err != nil {
		return nil, err
	}
	iid := &iidRenderClient
	if s.capture {
		iid = &iidCaptureClient
	}
	if err := hr(d.client.call(14, ptr(iid), d.service.out())); err != nil {
		return nil, err
	}
	d.buf = make([]float32, d.frames*s.format.Channels)
	s.lock.Lock()
	s.latency = int(lat * int64(s.format.Rate) / 1e7)
	s.setQueued(0)
	s.lock.Unlock()
	return d, nil
}

// defaultDevice returns the current default device and its id.
func (d *device) defaultDevice() (dev com, id string, err error) {
	flow := uintptr(0) // eRender
	if d.s.capture && !d.s.loopback {
		flow = 1 // eCapture
	}
	if err := hr(d.enum.call(4, flow, 0, dev.out())); err != nil {
		return com{}, "", err
	}
	var p *uint16
	if hr(dev.call(5, ptr(&p))) == nil && p != nil {
		id = syscall.UTF16ToString(unsafe.Slice(p, 256)[:utf16Len(p, 256)])
		procCoTaskFree.Call(ptr(p))
	}
	return dev, id, nil
}

func utf16Len(p *uint16, limit int) int {
	for i := 0; i < limit; i++ {
		if *(*uint16)(unsafe.Add(unsafe.Pointer(p), i*2)) == 0 {
			return i
		}
	}
	return limit
}

func (d *device) close() {
	d.service.release()
	d.client.release()
	d.enum.release()
}

func (d *device) run() error {
	s := d.s
	check := time.Now().Add(reopenCheck)
	for !s.quit.Load() {
		s.lock.Lock()
		err := d.step()
		s.lock.Unlock()
		if err != nil {
			return err
		}
		s.tick()
		if time.Now().After(check) {
			check = time.Now().Add(reopenCheck)
			dev, id, err := d.defaultDevice()
			dev.release()
			if err != nil || id != d.id {
				return nil
			}
		}
		wait := uint32(reopenCheck / time.Millisecond)
		if d.started {
			wait = 20
		}
		syscall.WaitForSingleObject(syscall.Handle(s.event), wait)
	}
	return nil
}

// step brings the device in line with the stream's state and moves what
// sound there is. Called with the lock held.
func (d *device) step() error {
	s := d.s
	if s.flush || !s.running {
		if d.started {
			if err := hr(d.client.call(11)); err != nil {
				return err
			}
			d.started = false
		}
		if s.flush {
			s.flush = false
			if err := hr(d.client.call(12)); err != nil {
				return err
			}
			s.setQueued(0)
		}
		if !s.running {
			return nil
		}
	}
	if s.capture {
		return d.record()
	}
	return d.play()
}

func (d *device) play() error {
	s, ch := d.s, d.s.format.Channels
	var pad uint32
	if err := hr(d.client.call(6, ptr(&pad))); err != nil {
		return err
	}
	if free := d.frames - int(pad); free > 0 {
		buf := d.buf[:free*ch]
		if n := s.pull(buf); n > 0 {
			var data *float32
			if err := hr(d.service.call(3, uintptr(n), ptr(&data))); err != nil {
				return err
			}
			out := unsafe.Slice(data, n*ch)
			if s.perm != nil {
				permute(out, buf[:n*ch], s.perm)
			} else {
				copy(out, buf)
			}
			if err := hr(d.service.call(4, uintptr(n), 0)); err != nil {
				return err
			}
			pad += uint32(n)
		}
	}
	s.setQueued(int(pad))
	return d.start()
}

func (d *device) start() error {
	if d.started {
		return nil
	}
	d.started = true
	d.recordedAt = time.Now()
	return hr(d.client.call(10))
}

func (d *device) record() error {
	s, ch := d.s, d.s.format.Channels
	if err := d.start(); err != nil {
		return err
	}
	got := false
	for {
		var n uint32
		if err := hr(d.service.call(5, ptr(&n))); err != nil {
			return err
		}
		if n == 0 {
			break
		}
		var data *float32
		var flags uint32
		if err := hr(d.service.call(3, ptr(&data), ptr(&n), ptr(&flags), 0, 0)); err != nil {
			return err
		}
		for off := 0; off < int(n); {
			k := min(int(n)-off, d.frames)
			buf := d.buf[:k*ch]
			switch {
			case flags&bufferFlagSilent != 0:
				clear(buf)
			case s.perm != nil:
				permute(buf, unsafe.Slice(data, int(n)*ch)[off*ch:(off+k)*ch], s.perm)
			default:
				copy(buf, unsafe.Slice(data, int(n)*ch)[off*ch:])
			}
			s.push(buf)
			off += k
		}
		if err := hr(d.service.call(4, uintptr(n))); err != nil {
			return err
		}
		got = true
	}
	now := time.Now()
	if got {
		d.recordedAt = now
	} else if s.loopback {
		// Windows delivers nothing while nothing plays.
		if idle := now.Sub(d.recordedAt); idle >= 30*time.Millisecond {
			n := min(int(idle*time.Duration(s.format.Rate)/time.Second), d.frames)
			clear(d.buf[:n*ch])
			s.push(d.buf[:n*ch])
			d.recordedAt = now
		}
	}
	return nil
}

// silentClock stands in for a missing device until it is time to look for
// one again.
func (s *stream) silentClock() {
	const period = 10 * time.Millisecond
	ch := s.format.Channels
	frames := s.format.Rate * int(bufferTime/time.Millisecond) / 1000
	buf := make([]float32, frames*ch)
	last := time.Now()
	pad, frac := 0, time.Duration(0)
	for end := last.Add(reopenCheck); !s.quit.Load() && last.Before(end); {
		syscall.WaitForSingleObject(syscall.Handle(s.event), uint32(period/time.Millisecond))
		now := time.Now()
		elapsed := now.Sub(last)
		last = now
		s.lock.Lock()
		if s.flush {
			s.flush, pad = false, 0
		}
		if s.running {
			t := elapsed*time.Duration(s.format.Rate) + frac
			n := int(t / time.Second)
			frac = t % time.Second
			if s.capture {
				for n > 0 {
					k := min(n, frames)
					clear(buf[:k*ch])
					s.push(buf[:k*ch])
					n -= k
				}
			} else {
				pad = max(pad-n, 0)
				pad += s.pull(buf[:(frames-pad)*ch])
			}
		}
		s.setQueued(pad)
		s.lock.Unlock()
		s.tick()
	}
}
