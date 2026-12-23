package kernel

// /dev/input/event0 and event1: the screen's touch panel (multi-touch,
// protocol B) and a keyboard, fed by the viewers (screen.Event). Each open
// has its own queue of events, as in Linux's evdev.

import (
	"encoding/binary"
	"fmt"
	"sync"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/screen"
	"github.com/shibukawa/bacon/internal/vfs"
)

const (
	inputMajor     = 13
	inputMinorBase = 64

	evSyn = 0x00
	evKey = 0x01
	evAbs = 0x03
	evRep = 0x14

	synReport  = 0
	synDropped = 3

	absX            = 0x00
	absY            = 0x01
	absMTSlot       = 0x2f
	absMTPositionX  = 0x35
	absMTPositionY  = 0x36
	absMTTrackingID = 0x39
	btnTouch        = 0x14a

	inputPropDirect = 0x01

	inputEventSize = 24
	evdevQueueMax  = 1024 // events
)

type absInfo struct{ value, min, max, fuzz, flat, res int32 }

// inputDev is an input device.
type inputDev struct {
	k       *Kernel
	name    string
	product uint16
	props   []byte // bitmaps
	evBits  []byte
	keyBits []byte
	absBits []byte

	mu      sync.Mutex
	abs     map[int]*absInfo
	keys    []byte // which keys are down
	clients map[*evdevFile]bool
	track   int32                 // the last tracking ID
	down    [screen.Fingers]bool  // which fingers touch
	ids     [screen.Fingers]int32 // their tracking IDs
}

func bitmap(n int, bits ...int) []byte {
	b := make([]byte, (n+7)/8)
	for _, i := range bits {
		b[i/8] |= 1 << (i % 8)
	}
	return b
}

// setupInput creates the touch panel and the keyboard.
func (k *Kernel) setupInput(dev, sys *vfs.Inode) {
	m := k.Screen.Mode
	res := int32(max(m.DPI, 1) * 10 / 254) // units (pixels) per mm
	touch := &inputDev{
		k: k, name: "bacon touchscreen", product: 1,
		props:   bitmap(32, inputPropDirect),
		evBits:  bitmap(32, evSyn, evKey, evAbs),
		keyBits: bitmap(0x300, btnTouch),
		absBits: bitmap(64, absX, absY, absMTSlot, absMTPositionX, absMTPositionY, absMTTrackingID),
		abs: map[int]*absInfo{
			absX:            {max: int32(m.Width - 1), res: res},
			absY:            {max: int32(m.Height - 1), res: res},
			absMTSlot:       {max: 9},
			absMTPositionX:  {max: int32(m.Width - 1), res: res},
			absMTPositionY:  {max: int32(m.Height - 1), res: res},
			absMTTrackingID: {value: -1, max: 65535},
		},
	}
	var keys []int
	for c := 1; c < 0x100; c++ { // KEY_ESC .. KEY_MICMUTE and so on, which includes KEY_BACK, KEY_HOMEPAGE
		keys = append(keys, c)
	}
	keys = append(keys, screen.KeyAppSelect) // recent apps (Android's APP_SWITCH)
	kbd := &inputDev{
		k: k, name: "bacon keyboard", product: 2,
		props:   bitmap(32),
		evBits:  bitmap(32, evSyn, evKey, evRep),
		keyBits: bitmap(0x300, keys...),
		absBits: bitmap(64),
	}
	k.inputs = []*inputDev{touch, kbd}
	in := vfs.NewInode(dev.FS, S_IFDIR|0o755)
	dev.SetChild("input", in)
	class := sys.Child("class")
	inputClass := vfs.NewInode(sys.FS, S_IFDIR|0o555)
	class.SetChild("input", inputClass)
	for i, d := range k.inputs {
		d.keys = make([]byte, len(d.keyBits))
		d.clients = map[*evdevFile]bool{}
		if d.abs == nil {
			d.abs = map[int]*absInfo{}
		}
		name := "event" + itoa(i)
		n := vfs.NewInode(dev.FS, S_IFCHR|0o660)
		n.Rdev = vfs.Mkdev(inputMajor, uint32(inputMinorBase+i))
		n.GID = 1004 // "input" on Android
		in.SetChild(name, n)
		dir := vfs.NewInode(sys.FS, S_IFDIR|0o555)
		inputClass.SetChild(name, dir)
		dev := itoa(inputMajor) + ":" + itoa(inputMinorBase+i)
		dir.SetChild("dev", genText(func() string { return dev + "\n" }))
		dir.SetChild("uevent", genText(func() string {
			return fmt.Sprintf("MAJOR=%d\nMINOR=%d\nDEVNAME=input/%s\n", inputMajor, inputMinorBase+i, name)
		}))
	}
}

func (k *Kernel) openInput(minor uint32) (FileOps, error) {
	i := int(minor) - inputMinorBase
	if i < 0 || i >= len(k.inputs) {
		return nil, ENXIO
	}
	d := k.inputs[i]
	f := &evdevFile{d: d}
	d.mu.Lock()
	d.clients[f] = true
	d.mu.Unlock()
	return f, nil
}

// screenInput turns a viewer's input into events.
func (k *Kernel) screenInput(e screen.Event) {
	if len(k.inputs) < 2 {
		return
	}
	type ev struct {
		typ, code uint16
		value     int32
	}
	var evs []ev
	var d *inputDev
	switch e.Kind {
	case screen.TouchDown, screen.TouchMove, screen.TouchUp:
		d = k.inputs[0]
		m := k.Screen.Mode
		x := min(max(e.X, 0), int32(m.Width-1))
		y := min(max(e.Y, 0), int32(m.Height-1))
		slot := int(e.Slot)
		if slot >= screen.Fingers {
			return
		}
		d.mu.Lock()
		// The first finger touching is the one of the single-touch axes.
		first, any := -1, false
		for i, dn := range d.down {
			if dn && first < 0 {
				first = i
			}
			any = any || dn
		}
		sel := ev{evAbs, absMTSlot, int32(slot)}
		switch {
		case e.Kind == screen.TouchDown && !d.down[slot]:
			d.down[slot] = true
			d.track = (d.track + 1) & 0xffff
			d.ids[slot] = d.track
			evs = append(evs, sel, ev{evAbs, absMTTrackingID, d.track},
				ev{evAbs, absMTPositionX, x}, ev{evAbs, absMTPositionY, y})
			if !any {
				evs = append(evs, ev{evKey, btnTouch, 1})
			}
			if !any || slot < first {
				evs = append(evs, ev{evAbs, absX, x}, ev{evAbs, absY, y})
			}
		case e.Kind == screen.TouchMove && d.down[slot]:
			evs = append(evs, sel, ev{evAbs, absMTPositionX, x}, ev{evAbs, absMTPositionY, y})
			if slot == first {
				evs = append(evs, ev{evAbs, absX, x}, ev{evAbs, absY, y})
			}
		case e.Kind == screen.TouchUp && d.down[slot]:
			d.down[slot] = false
			evs = append(evs, sel, ev{evAbs, absMTTrackingID, -1})
			left := false
			for _, dn := range d.down {
				left = left || dn
			}
			if !left {
				evs = append(evs, ev{evKey, btnTouch, 0})
			}
		}
		d.mu.Unlock()
	case screen.KeyDown, screen.KeyUp:
		d = k.inputs[1]
		if e.Code == 0 || int(e.Code) >= 8*len(d.keyBits) || d.keyBits[e.Code/8]&(1<<(e.Code%8)) == 0 {
			return
		}
		v := int32(0)
		if e.Kind == screen.KeyDown {
			v = 1
		}
		evs = append(evs, ev{evKey, e.Code, v})
	}
	if len(evs) == 0 {
		return
	}
	evs = append(evs, ev{evSyn, synReport, 0})
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, x := range evs {
		switch x.typ {
		case evAbs:
			if a := d.abs[int(x.code)]; a != nil {
				a.value = x.value
			}
		case evKey:
			if x.value != 0 {
				d.keys[x.code/8] |= 1 << (x.code % 8)
			} else {
				d.keys[x.code/8] &^= 1 << (x.code % 8)
			}
		}
	}
	real, mono := k.realNow(), k.monoNow()
	for f := range d.clients {
		ts := real
		if f.clock != 0 && f.clock != 5 {
			ts = mono
		}
		f.mu.Lock()
		if len(f.queue)/inputEventSize+len(evs) > evdevQueueMax {
			f.queue = f.queue[:0]
			f.queue = appendInputEvent(f.queue, ts, evSyn, synDropped, 0)
		}
		for _, x := range evs {
			f.queue = appendInputEvent(f.queue, ts, x.typ, x.code, x.value)
		}
		f.mu.Unlock()
		f.q.Notify()
	}
}

func appendInputEvent(b []byte, ts time.Duration, typ, code uint16, value int32) []byte {
	var e [inputEventSize]byte
	le := binary.LittleEndian
	le.PutUint64(e[0:], uint64(ts/time.Second))
	le.PutUint64(e[8:], uint64(ts%time.Second/time.Microsecond))
	le.PutUint16(e[16:], typ)
	le.PutUint16(e[18:], code)
	le.PutUint32(e[20:], uint32(value))
	return append(b, e[:]...)
}

// evdevFile is one open of an input device.
type evdevFile struct {
	fileBase
	d       *inputDev
	q       WaitQueue
	mu      sync.Mutex
	queue   []byte
	clock   int // of the timestamps: CLOCK_REALTIME unless EVIOCSCLOCKID
	revoked bool
}

func (f *evdevFile) Queue() *WaitQueue { return &f.q }

func (f *evdevFile) Readiness(mask uint32) uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := uint32(POLLOUT)
	if len(f.queue) > 0 {
		r |= POLLIN
	}
	if f.revoked {
		r |= POLLERR | POLLHUP
	}
	return r & mask
}

func (f *evdevFile) Stat(*File) (Stat, error) { return Stat{Mode: S_IFCHR | 0o660, Nlink: 1}, nil }

func (f *evdevFile) Release() {
	f.d.mu.Lock()
	delete(f.d.clients, f)
	f.d.mu.Unlock()
}

func (f *evdevFile) Read(t *Thread, file *File, p []byte) (int, error) {
	if len(p) < inputEventSize {
		return 0, EINVAL
	}
	ch := make(chan struct{}, 1)
	f.q.Subscribe(ch)
	defer f.q.Unsubscribe(ch)
	for {
		f.mu.Lock()
		if f.revoked {
			f.mu.Unlock()
			return 0, ENODEV
		}
		if len(f.queue) > 0 {
			n := min(len(p)/inputEventSize*inputEventSize, len(f.queue))
			copy(p, f.queue[:n])
			f.queue = f.queue[n:]
			f.mu.Unlock()
			return n, nil
		}
		f.mu.Unlock()
		if file.NonBlock() {
			return 0, EAGAIN
		}
		if err := t.Block(ch, -1); err == EINTR {
			return 0, ERESTARTSYS
		}
	}
}

// Write injects events, as Linux lets a process do.
func (f *evdevFile) Write(t *Thread, file *File, p []byte) (int, error) {
	return len(p) / inputEventSize * inputEventSize, nil
}

func (f *evdevFile) Ioctl(t *Thread, file *File, cmd, arg uint64) (uint64, error) {
	if cmd>>8&0xff != 'E' {
		return 0, ENOTTY
	}
	d := f.d
	le := binary.LittleEndian
	nr, size, dir := cmd&0xff, int(cmd>>16&0x3fff), cmd>>30
	out := func(b []byte) (uint64, error) {
		n := min(len(b), size)
		if err := t.P.MM.CopyOut(arg, b[:n]); err != nil {
			return 0, EFAULT
		}
		return uint64(n), nil
	}
	in := func(n int) ([]byte, error) {
		b := make([]byte, n)
		if err := t.P.MM.CopyIn(arg, b); err != nil {
			return nil, EFAULT
		}
		return b, nil
	}
	cstr := func(s string) (uint64, error) { return out(append([]byte(s), 0)) }
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case nr == 0x01 && dir == 2: // EVIOCGVERSION
		var b [4]byte
		le.PutUint32(b[:], 0x010001)
		_, err := out(b[:])
		return 0, err
	case nr == 0x02 && dir == 2: // EVIOCGID
		var b [8]byte
		le.PutUint16(b[0:], 0x06) // BUS_VIRTUAL
		le.PutUint16(b[2:], 0xbac0)
		le.PutUint16(b[4:], d.product)
		le.PutUint16(b[6:], 1)
		_, err := out(b[:])
		return 0, err
	case nr == 0x03 && dir == 2: // EVIOCGREP
		var b [8]byte
		le.PutUint32(b[0:], 250)
		le.PutUint32(b[4:], 33)
		_, err := out(b[:])
		return 0, err
	case nr == 0x03 && dir == 1: // EVIOCSREP
		return 0, nil
	case nr == 0x06 && dir == 2: // EVIOCGNAME
		return cstr(d.name)
	case nr == 0x07 && dir == 2: // EVIOCGPHYS
		return cstr("bacon/" + d.name)
	case nr == 0x08 && dir == 2: // EVIOCGUNIQ
		return 0, ENOENT
	case nr == 0x09 && dir == 2: // EVIOCGPROP
		return out(d.props)
	case nr == 0x0a && dir == 2: // EVIOCGMTSLOTS: the code, then a value per slot
		b, err := in(4)
		if err != nil {
			return 0, err
		}
		code := int(le.Uint32(b))
		a := d.abs[code]
		if a == nil || code < absMTSlot {
			return 0, EINVAL
		}
		vals := make([]byte, size)
		le.PutUint32(vals, uint32(code))
		for i := 4; i+4 <= size; i += 4 {
			v := int32(0)
			if code == absMTTrackingID {
				v = -1
			}
			if i == 4 {
				v = a.value // slot 0
			}
			le.PutUint32(vals[i:], uint32(v))
		}
		_, err = out(vals)
		return 0, err
	case nr == 0x18 && dir == 2: // EVIOCGKEY
		return out(d.keys)
	case (nr == 0x19 || nr == 0x1a || nr == 0x1b) && dir == 2: // EVIOCGLED, EVIOCGSND, EVIOCGSW
		return out(make([]byte, size))
	case nr >= 0x20 && nr < 0x40 && dir == 2: // EVIOCGBIT
		switch nr - 0x20 {
		case 0:
			return out(d.evBits)
		case evKey:
			return out(d.keyBits)
		case evAbs:
			return out(d.absBits)
		default:
			return out(make([]byte, size))
		}
	case nr >= 0x40 && nr < 0x80 && dir == 2: // EVIOCGABS
		a := d.abs[int(nr-0x40)]
		if a == nil {
			return 0, EINVAL
		}
		var b [24]byte
		for i, v := range []int32{a.value, a.min, a.max, a.fuzz, a.flat, a.res} {
			le.PutUint32(b[4*i:], uint32(v))
		}
		_, err := out(b[:])
		return 0, err
	case nr >= 0xc0 && nr < 0x100 && dir == 1: // EVIOCSABS
		return 0, nil
	case nr == 0x84 && dir == 2: // EVIOCGEFFECTS
		_, err := out(make([]byte, 4))
		return 0, err
	case nr == 0x90 && dir == 1: // EVIOCGRAB: the argument is the value
		return 0, nil
	case nr == 0x91 && dir == 1: // EVIOCREVOKE
		f.mu.Lock()
		f.revoked = true
		f.mu.Unlock()
		f.q.Notify()
		return 0, nil
	case nr == 0x92 && dir == 2, nr == 0x93 && dir == 1: // EVIOCGMASK, EVIOCSMASK: all events go
		return 0, nil
	case nr == 0xa0 && dir == 1: // EVIOCSCLOCKID
		b, err := in(4)
		if err != nil {
			return 0, err
		}
		c := int(int32(le.Uint32(b)))
		if c != 0 && c != 1 && c != 7 { // REALTIME, MONOTONIC, BOOTTIME
			return 0, EINVAL
		}
		f.mu.Lock()
		f.clock = c
		f.mu.Unlock()
		return 0, nil
	}
	t.P.k.Unsupported(fmt.Sprintf("evdev ioctl %#x", cmd))
	return 0, EINVAL
}
