package kernel

// /dev/dri/card0: a KMS device with one screen (Kernel.Screen). One CRTC,
// one encoder, one connector with one mode, and a primary plane; dumb
// buffers; legacy and atomic modesetting, page flip and vblank events, out
// fences. What drm_hwcomposer and modetest use.
//
// Dumb buffers are host memory mapped into the guest as windows, the same
// memory that viewers show (screen.Buffer: IOSurfaces on macOS). A commit
// shows the plane's buffer on the screen; the flip completes at the first
// vblank after the viewers have it on their windows (screen.Server.Show), so
// a buffer is free again, as in Linux, once the flip that replaced it is
// done. Vblanks come from a clock of the mode's refresh rate.

import (
	"encoding/binary"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/screen"
	"github.com/shibukawa/bacon/internal/vfs"
	"github.com/shibukawa/bacon/internal/virgl"
	"github.com/shibukawa/bacon/internal/vm"
	"github.com/shibukawa/hwmediacodec"
)

const (
	cardMinor = 0

	kmsPlane     = 31
	kmsCRTC      = 32
	kmsEncoder   = 33
	kmsConnector = 34

	objCRTC      = 0xcccccccc
	objConnector = 0xc0c0c0c0
	objEncoder   = 0xe0e0e0e0
	objFB        = 0xfbfbfbfb
	objBlob      = 0xbbbbbbbb
	objPlane     = 0xeeeeeeee

	propRange       = 1 << 1
	propImmutable   = 1 << 2
	propEnum        = 1 << 3
	propBlob        = 1 << 4
	propObject      = 1 << 6
	propSignedRange = 2 << 6
	propAtomic      = 0x80000000

	modeInfoSize = 68
	kmsEventSize = 32
	kmsEventMax  = 4096 // bytes of events a file may have waiting, as in Linux
)

var kmsDebug = os.Getenv("BACON_TRACE_KMS") != ""

// Properties. CRTC_ID is the same property on planes and connectors.
const (
	propType = iota + 1
	propFBID
	propCRTCID
	propSrcX
	propSrcY
	propSrcW
	propSrcH
	propCrtcX
	propCrtcY
	propCrtcW
	propCrtcH
	propInFence
	propActive
	propModeID
	propOutFence
	propDPMS
)

type kmsEnum struct {
	value uint64
	name  string
}

type kmsProp struct {
	name   string
	flags  uint32
	values []uint64 // range: min, max; object: the type
	enums  []kmsEnum
}

var kmsProps = map[uint32]kmsProp{
	propType:     {"type", propEnum | propImmutable, nil, []kmsEnum{{0, "Overlay"}, {1, "Primary"}, {2, "Cursor"}}},
	propFBID:     {"FB_ID", propObject | propAtomic, []uint64{objFB}, nil},
	propCRTCID:   {"CRTC_ID", propObject | propAtomic, []uint64{objCRTC}, nil},
	propSrcX:     {"SRC_X", propRange | propAtomic, []uint64{0, 1<<32 - 1}, nil},
	propSrcY:     {"SRC_Y", propRange | propAtomic, []uint64{0, 1<<32 - 1}, nil},
	propSrcW:     {"SRC_W", propRange | propAtomic, []uint64{0, 1<<32 - 1}, nil},
	propSrcH:     {"SRC_H", propRange | propAtomic, []uint64{0, 1<<32 - 1}, nil},
	propCrtcX:    {"CRTC_X", propSignedRange | propAtomic, []uint64{s64(-1 << 31), 1<<31 - 1}, nil},
	propCrtcY:    {"CRTC_Y", propSignedRange | propAtomic, []uint64{s64(-1 << 31), 1<<31 - 1}, nil},
	propCrtcW:    {"CRTC_W", propRange | propAtomic, []uint64{0, 1<<31 - 1}, nil},
	propCrtcH:    {"CRTC_H", propRange | propAtomic, []uint64{0, 1<<31 - 1}, nil},
	propInFence:  {"IN_FENCE_FD", propSignedRange | propAtomic, []uint64{s64(-1), 1<<31 - 1}, nil},
	propActive:   {"ACTIVE", propRange | propAtomic, []uint64{0, 1}, nil},
	propModeID:   {"MODE_ID", propBlob | propAtomic, nil, nil},
	propOutFence: {"OUT_FENCE_PTR", propRange | propAtomic, []uint64{0, 1<<64 - 1}, nil},
	propDPMS:     {"DPMS", propEnum, nil, []kmsEnum{{0, "On"}, {1, "Standby"}, {2, "Suspend"}, {3, "Off"}}},
}

func s64(v int64) uint64 { return uint64(v) }

// The properties of each object, in order.
var (
	planeProps     = []uint32{propType, propFBID, propCRTCID, propSrcX, propSrcY, propSrcW, propSrcH, propCrtcX, propCrtcY, propCrtcW, propCrtcH, propInFence}
	crtcProps      = []uint32{propActive, propModeID, propOutFence}
	connectorProps = []uint32{propDPMS, propCRTCID}
)

// kmsFormats are the formats of the plane: what viewers show.
var kmsFormats = []uint32{screen.XRGB8888, screen.ARGB8888, screen.XBGR8888, screen.ABGR8888}

// kmsBuffer is a dumb buffer. Handles, framebuffers and dma-bufs hold
// references; its memory goes when the last one does and the guest has
// unmapped it.
type kmsBuffer struct {
	off    uint64 // of mmap
	size   uint64
	sb     *screen.Buffer
	w      *vm.Window
	obj    *mm.SharedObject
	refs   int // guarded by kmsDevice.mu
	pitch  uint32
	height uint32
	res    uint32 // what RESOURCE_INFO says (goldfish_media.go)
}

type kmsFB struct {
	id                    uint32
	owner                 *kmsFile
	buf                   *kmsBuffer
	format, width, height uint32
	pitch, offset         uint32
	handle                uint32
}

type kmsBlob struct {
	id    uint32
	owner *kmsFile // nil: the device's
	data  []byte
}

// kmsState is what the hardware would be set to.
type kmsState struct {
	active    bool
	mode      *kmsBlob
	fb        *kmsFB
	planeCRTC bool
	src       [4]uint32 // x, y, w, h in 16.16
	dst       [4]int64  // x, y, w, h
	connCRTC  bool
	dpms      uint64
}

// kmsCommit is a commit on its way to the screen.
type kmsCommit struct {
	file     *kmsFile
	event    bool
	userData uint64
	inFence  *gpuFence
	outFence *gpuFence
	frame    *screen.Frame
	done     chan struct{}
}

type kmsDevice struct {
	k             *Kernel
	scanoutWarned bool // that the GPU makes no buffers
	scr           *screen.Server
	modeB         []byte // drm_mode_modeinfo of the one mode
	start         time.Time
	period        time.Duration

	mu      sync.Mutex
	bufs    map[uint64]*kmsBuffer // by mmap offset
	fbs     map[uint32]*kmsFB
	blobs   map[uint32]*kmsBlob
	nextID  uint32
	nextOff uint64
	nextRes uint32
	state   kmsState
	pending *kmsCommit
}

// kmsFile is one open of the device.
type kmsFile struct {
	fileBase
	d         *kmsDevice
	q         WaitQueue
	handles   map[uint32]*kmsBuffer // guarded by d.mu
	next      uint32
	atomic    bool
	universal bool
	events    []byte
}

func newKMS(k *Kernel, scr *screen.Server) *kmsDevice {
	m := scr.Mode
	refresh := max(m.Refresh, 1)
	d := &kmsDevice{
		k: k, scr: scr, start: time.Now(), period: time.Second / time.Duration(refresh),
		bufs: map[uint64]*kmsBuffer{}, fbs: map[uint32]*kmsFB{}, blobs: map[uint32]*kmsBlob{},
		nextID: 100, state: kmsState{dpms: 0},
	}
	d.modeB = modeInfo(m.Width, m.Height, refresh)
	return d
}

// modeInfo is a drm_mode_modeinfo with blanking much like a panel's.
func modeInfo(w, h, refresh int) []byte {
	b := make([]byte, modeInfoSize)
	le := binary.LittleEndian
	hs, he, ht := w+48, w+80, w+160
	vs, ve, vt := h+3, h+13, h+40
	le.PutUint32(b[0:], uint32(ht*vt*refresh/1000)) // clock, kHz
	for i, v := range []int{w, hs, he, ht, 0, h, vs, ve, vt, 0} {
		le.PutUint16(b[4+2*i:], uint16(v))
	}
	le.PutUint32(b[24:], uint32(refresh))
	le.PutUint32(b[28:], 0x5)                // flags: +hsync, +vsync
	le.PutUint32(b[32:], 1<<3|1<<6)          // type: PREFERRED | DRIVER
	copy(b[36:], fmt.Sprintf("%dx%d", w, h)) // name
	return b
}

func modeSize(b []byte) (int, int) {
	return int(binary.LittleEndian.Uint16(b[4:])), int(binary.LittleEndian.Uint16(b[14:]))
}

// setupDisplay creates /dev/dri/card0, the input devices, and what sysfs
// has of them.
func (k *Kernel) setupDisplay(dev, sys *vfs.Inode) {
	k.kms = newKMS(k, k.Screen)
	dri := dev.Child("dri")
	if dri == nil {
		dri = vfs.NewInode(dev.FS, S_IFDIR|0o755)
		dev.SetChild("dri", dri)
	}
	n := vfs.NewInode(dev.FS, S_IFCHR|0o666)
	n.Rdev = vfs.Mkdev(drmMajor, cardMinor)
	n.GID = 44 // "video"
	dri.SetChild("card0", n)

	dir := func(parent *vfs.Inode, name string) *vfs.Inode {
		if c := parent.Child(name); c != nil {
			return c
		}
		d := vfs.NewInode(parent.FS, S_IFDIR|0o555)
		parent.SetChild(name, d)
		return d
	}
	link := func(parent *vfs.Inode, name, target string) {
		l := vfs.NewInode(parent.FS, S_IFLNK|0o777)
		l.Target = target
		parent.SetChild(name, l)
	}
	text := func(parent *vfs.Inode, name, s string) {
		parent.SetChild(name, genText(func() string { return s }))
	}
	const devPath = "/sys/devices/platform/bacon-display"
	disp := dir(dir(dir(sys, "devices"), "platform"), "bacon-display")
	link(disp, "subsystem", "/sys/bus/platform")
	text(disp, "uevent", "DRIVER=bacon\nMODALIAS=platform:bacon-display\n")
	card := dir(dir(disp, "drm"), "card0")
	link(card, "device", devPath)
	link(card, "subsystem", "/sys/class/drm")
	text(card, "dev", itoa(drmMajor)+":"+itoa(cardMinor)+"\n")
	text(card, "uevent", "MAJOR="+itoa(drmMajor)+"\nMINOR="+itoa(cardMinor)+"\nDEVNAME=dri/card0\nDEVTYPE=drm_minor\n")
	link(dir(dir(sys, "class"), "drm"), "card0", devPath+"/drm/card0")
	link(dir(dir(sys, "dev"), "char"), itoa(drmMajor)+":"+itoa(cardMinor), devPath+"/drm/card0")
	if k.GPU {
		// renderD128 is the screen's too (gpuMinor): gralloc's buffers.
		r := vfs.NewInode(dev.FS, S_IFCHR|0o666)
		r.Rdev = vfs.Mkdev(drmMajor, renderMinor)
		r.GID = 993 // "render"
		dri.SetChild("renderD128", r)
		node := dir(dir(disp, "drm"), "renderD128")
		link(node, "device", devPath)
		link(node, "subsystem", "/sys/class/drm")
		text(node, "dev", itoa(drmMajor)+":"+itoa(renderMinor)+"\n")
		text(node, "uevent", "MAJOR="+itoa(drmMajor)+"\nMINOR="+itoa(renderMinor)+"\nDEVNAME=dri/renderD128\nDEVTYPE=drm_minor\n")
		link(dir(dir(sys, "class"), "drm"), "renderD128", devPath+"/drm/renderD128")
		link(dir(dir(sys, "dev"), "char"), itoa(drmMajor)+":"+itoa(renderMinor), devPath+"/drm/renderD128")
	}

	k.setupInput(dev, sys)
	k.Screen.OnInput = k.screenInput
}

func (k *Kernel) openCard() (FileOps, error) {
	if k.kms == nil {
		return nil, ENODEV
	}
	return &kmsFile{d: k.kms, handles: map[uint32]*kmsBuffer{}}, nil
}

// seqAt is the number of the vblank period that t is in.
func (d *kmsDevice) seqAt(t time.Time) uint32 { return uint32(t.Sub(d.start) / d.period) }

// vblankTime is when vblank seq happens.
func (d *kmsDevice) vblankTime(seq uint32) time.Time {
	cur := d.seqAt(time.Now())
	return d.start.Add(time.Duration(uint64(cur)+uint64(int32(seq-cur))) * d.period)
}

func (f *kmsFile) Queue() *WaitQueue { return &f.q }

func (f *kmsFile) Readiness(mask uint32) uint32 {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	r := uint32(POLLOUT)
	if len(f.events) > 0 {
		r |= POLLIN
	}
	return r & mask
}

func (f *kmsFile) Stat(*File) (Stat, error) { return Stat{Mode: S_IFCHR | 0o666, Nlink: 1}, nil }

// Read returns the events waiting, whole.
func (f *kmsFile) Read(t *Thread, file *File, p []byte) (int, error) {
	d := f.d
	ch := make(chan struct{}, 1)
	f.q.Subscribe(ch)
	defer f.q.Unsubscribe(ch)
	for {
		d.mu.Lock()
		if len(f.events) > 0 {
			n := 0
			for n+kmsEventSize <= len(p) && n < len(f.events) {
				n += kmsEventSize
			}
			copy(p, f.events[:n])
			f.events = f.events[n:]
			d.mu.Unlock()
			return n, nil
		}
		d.mu.Unlock()
		if file.NonBlock() {
			return 0, EAGAIN
		}
		if err := t.Block(ch, -1); err == EINTR {
			return 0, ERESTARTSYS
		}
	}
}

// eventLocked queues a vblank (1) or flip (2) event.
func (f *kmsFile) eventLocked(typ uint32, userData uint64, seq uint32) {
	if len(f.events)+kmsEventSize > kmsEventMax {
		return
	}
	now := f.d.k.monoNow()
	b := make([]byte, kmsEventSize)
	le := binary.LittleEndian
	le.PutUint32(b[0:], typ)
	le.PutUint32(b[4:], kmsEventSize)
	le.PutUint64(b[8:], userData)
	le.PutUint32(b[16:], uint32(now/time.Second))
	le.PutUint32(b[20:], uint32(now%time.Second/time.Microsecond))
	le.PutUint32(b[24:], seq)
	le.PutUint32(b[28:], kmsCRTC)
	f.events = append(f.events, b...)
	f.q.Notify()
}

func (f *kmsFile) Release() {
	d := f.d
	d.mu.Lock()
	// Its framebuffers go, and with them the plane if it shows one.
	var gone []*kmsFB
	for id, fb := range d.fbs {
		if fb.owner == f {
			delete(d.fbs, id)
			gone = append(gone, fb)
		}
	}
	for id, b := range d.blobs {
		if b.owner == f {
			delete(d.blobs, id)
		}
	}
	if d.pending != nil && d.pending.file == f {
		d.pending.file = nil
	}
	hs := f.handles
	f.handles = nil
	d.mu.Unlock()
	d.dropFBs(gone)
	d.mu.Lock()
	for _, b := range hs {
		d.putLocked(b)
	}
	d.mu.Unlock()
}

// dropFBs takes framebuffers that are gone off the plane.
func (d *kmsDevice) dropFBs(gone []*kmsFB) {
	if len(gone) == 0 {
		return
	}
	d.mu.Lock()
	for {
		shown := false
		for _, fb := range gone {
			if d.state.fb == fb {
				shown = true
			}
		}
		if !shown {
			break
		}
		if d.pending != nil {
			c := d.pending
			d.mu.Unlock()
			<-c.done
			d.mu.Lock()
			continue
		}
		st := d.state
		st.fb, st.planeCRTC = nil, false
		d.applyLocked(st, &kmsCommit{})
	}
	for _, fb := range gone {
		d.putLocked(fb.buf)
	}
	d.mu.Unlock()
}

func (d *kmsDevice) putLocked(b *kmsBuffer) {
	b.refs--
	if b.refs > 0 {
		return
	}
	delete(d.bufs, b.off)
	if b.sb != nil {
		d.scr.Forget(b.sb)
	}
	b.obj.Release()
	d.k.M.Mem.PutWindow(b.w) // frees the memory once the guest's mappings are gone
}

func (f *kmsFile) Mmap(off, length uint64) (*mm.SharedObject, uint64, error) {
	d := f.d
	d.mu.Lock()
	defer d.mu.Unlock()
	b := d.bufs[off]
	if b == nil || length > b.w.Size {
		return nil, 0, EINVAL
	}
	return b.obj, 0, nil
}

// newBuffer allocates a dumb buffer.
// kmsMaxBlob bounds a dumb buffer that is no picture (wider or higher than
// 8192 pixels): 256 MiB. minigbm rounds the height up to 64 rows, so that a
// camera's JPEG buffer of 3 MiB asks for 192 MiB; the pages that are not
// written take no memory.
const kmsMaxBlob = 256 << 20

func (d *kmsDevice) newBuffer(width, height, pitch uint32, size uint64) (*kmsBuffer, error) {
	mem := d.k.M.Mem
	if !mem.HasWindows() {
		d.k.Unsupported("kms: dumb buffers need host windows (not with the stub backend)")
		return nil, ENOMEM
	}
	hp := uint64(os.Getpagesize())
	size = (size + hp - 1) &^ (hp - 1)
	var w *vm.Window
	newBuffer := screen.NewBuffer
	if d.k.GPU {
		// The render node imports them (PRIME), for Venus to draw into:
		// their memory must be what the GPU can have: shared memory that
		// the render server maps on macOS, the GPU's own on Windows and on
		// Linux (amdgpu imports no shared memory).
		newBuffer = screen.NewGPUBuffer
		if f, err := virgl.NewScanout(pitch, uint32((size+uint64(pitch)-1)/uint64(pitch))); err == nil {
			newBuffer = func(width, height, pitch uint32, size uint64) (*screen.Buffer, error) {
				b, err := screen.NewBufferOf(f, width, height, pitch, size)
				if err != nil {
					f.Close()
				}
				return b, err
			}
		} else if err != virgl.ErrUnavailable && !d.scanoutWarned {
			d.scanoutWarned = true
			fmt.Fprintf(os.Stderr, "bacon: kms: %v; the screen's buffers are shared memory\n", err)
		}
	}
	sb, err := newBuffer(width, height, pitch, size)
	if err == nil {
		if w, err = mem.AddFileWindow(sb.File, 0, sb.Host, sb.Size, true, sb.Free); err != nil {
			sb.Free()
		}
	} else {
		// Memory of bacon's own, which only the guest sees (and tests).
		if err != screen.ErrUnsupported {
			fmt.Fprintf(os.Stderr, "bacon: kms: %v\n", err)
		}
		host, aerr := vm.AllocHost(size)
		if aerr != nil {
			return nil, ENOMEM
		}
		sb = &screen.Buffer{Host: host, Size: size, Width: width, Height: height, Pitch: pitch}
		if w, err = mem.AddWindow(host, size, true, func() { vm.FreeHost(host) }); err != nil {
			vm.FreeHost(host)
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "bacon: kms: cannot map a buffer of %d bytes: %v\n", size, err)
		return nil, ENOMEM
	}
	b := &kmsBuffer{size: size, sb: sb, w: w, obj: mm.NewHostObject(mem, w.PA, w.Size/mm.PageSize), refs: 1, pitch: pitch, height: height}
	d.mu.Lock()
	d.nextOff++
	b.off = d.nextOff << 32
	d.nextRes++
	b.res = d.nextRes
	d.bufs[b.off] = b
	d.mu.Unlock()
	return b, nil
}

func (f *kmsFile) addHandleLocked(b *kmsBuffer) uint32 {
	for h, x := range f.handles {
		if x == b {
			f.d.putLocked(b) // the caller's reference: there is one already
			return h
		}
	}
	f.next++
	f.handles[f.next] = b
	return f.next
}

func (f *kmsFile) Ioctl(t *Thread, file *File, cmd, arg uint64) (uint64, error) {
	if cmd>>8&0xff != 'd' {
		return 0, ENOTTY
	}
	nr, size := uint32(cmd&0xff), int(cmd>>16&0x3fff)
	if size > 256 {
		return 0, EINVAL
	}
	b := make([]byte, max(size, 128))
	if size > 0 && cmd>>30&1 != 0 { // _IOC_WRITE
		if err := t.P.MM.CopyIn(arg, b[:size]); err != nil {
			return 0, EFAULT
		}
	}
	err := f.ioctl(t, nr, b)
	if kmsDebug {
		fmt.Fprintf(os.Stderr, "kms ioctl %#x size %d: %v\n", nr, size, err)
	}
	if err != nil {
		return 0, err
	}
	if size > 0 && cmd>>30&2 != 0 { // _IOC_READ
		if err := t.P.MM.CopyOut(arg, b[:size]); err != nil {
			return 0, EFAULT
		}
	}
	return 0, nil
}

// putIDs writes ids to the user's array at ptr if it has room for all
// (count, what the user said it has), as Linux does.
func putIDs(t *Thread, ptr uint64, count uint32, ids []uint32) error {
	if ptr == 0 || count < uint32(len(ids)) || len(ids) == 0 {
		return nil
	}
	b := make([]byte, 4*len(ids))
	for i, id := range ids {
		binary.LittleEndian.PutUint32(b[4*i:], id)
	}
	if err := t.P.MM.CopyOut(ptr, b); err != nil {
		return EFAULT
	}
	return nil
}

func putU64s(t *Thread, ptr uint64, count uint32, vs []uint64) error {
	if ptr == 0 || count < uint32(len(vs)) || len(vs) == 0 {
		return nil
	}
	b := make([]byte, 8*len(vs))
	for i, v := range vs {
		binary.LittleEndian.PutUint64(b[8*i:], v)
	}
	if err := t.P.MM.CopyOut(ptr, b); err != nil {
		return EFAULT
	}
	return nil
}

func (f *kmsFile) ioctl(t *Thread, nr uint32, b []byte) error {
	le := binary.LittleEndian
	d := f.d
	switch nr {
	case 0x00: // VERSION
		le.PutUint32(b[0:], 1)
		le.PutUint32(b[4:], 0)
		le.PutUint32(b[8:], 0)
		// The name of Linux's virtual KMS driver, which this is too:
		// minigbm (Android's gralloc) takes dumb buffers from drivers it
		// knows by name, vkms among them. The emulator's composer (Android
		// 17's SDK vendor) takes only virtio-gpu's, which images that
		// have it ask for (androidboot.bacon.drm).
		name := "vkms"
		if t.P.k.bootParam("androidboot.bacon.drm") == "virtio_gpu" {
			name = "virtio_gpu"
		}
		for i, s := range []string{name, "20261222", "bacon display (virtual KMS)"} {
			lenOff, ptrOff := 16+16*i, 24+16*i
			if n := le.Uint64(b[lenOff:]); n > 0 && le.Uint64(b[ptrOff:]) != 0 {
				c := []byte(s)
				if uint64(len(c)) > n {
					c = c[:n]
				}
				if err := t.P.MM.CopyOut(le.Uint64(b[ptrOff:]), c); err != nil {
					return EFAULT
				}
			}
			le.PutUint64(b[lenOff:], uint64(len(s)))
		}
		return nil

	case 0x01: // GET_UNIQUE
		const unique = "bacon-display"
		if n := le.Uint64(b); n >= uint64(len(unique)) && le.Uint64(b[8:]) != 0 {
			if err := t.P.MM.CopyOut(le.Uint64(b[8:]), []byte(unique)); err != nil {
				return EFAULT
			}
		}
		le.PutUint64(b, uint64(len(unique)))
		return nil

	case 0x02: // GET_MAGIC
		le.PutUint32(b, 1)
		return nil

	case 0x11, 0x1e, 0x1f: // AUTH_MAGIC, SET_MASTER, DROP_MASTER: anyone may
		return nil

	case 0x0c: // GET_CAP
		var v uint64
		switch le.Uint64(b) {
		case 0x1: // DUMB_BUFFER
			v = 1
		case 0x2: // VBLANK_HIGH_CRTC
			v = 1
		case 0x3: // DUMB_PREFERRED_DEPTH
			v = 24
		case 0x4: // DUMB_PREFER_SHADOW
			v = 0
		case 0x5: // PRIME
			v = 3
		case 0x6: // TIMESTAMP_MONOTONIC
			v = 1
		case 0x7, 0x10, 0x11, 0x13, 0x14, 0x15: // ASYNC_PAGE_FLIP, ADDFB2_MODIFIERS, PAGE_FLIP_TARGET, SYNCOBJ(_TIMELINE), ATOMIC_ASYNC_PAGE_FLIP
			v = 0
		case 0x8, 0x9: // CURSOR_WIDTH, CURSOR_HEIGHT
			v = 64
		case 0x12: // CRTC_IN_VBLANK_EVENT
			v = 1
		default:
			return EINVAL
		}
		le.PutUint64(b[8:], v)
		return nil

	case 0x0d: // SET_CLIENT_CAP
		c, v := le.Uint64(b), le.Uint64(b[8:])
		if v > 1 {
			return EINVAL
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		switch c {
		case 1, 4: // STEREO_3D, ASPECT_RATIO
		case 2: // UNIVERSAL_PLANES
			f.universal = v == 1
		case 3: // ATOMIC
			f.atomic = v == 1
			if f.atomic {
				f.universal = true
			}
		case 5: // WRITEBACK_CONNECTORS: there are none
			if !f.atomic {
				return EINVAL
			}
		default:
			return EINVAL
		}
		return nil

	case 0x09: // GEM_CLOSE
		d.mu.Lock()
		defer d.mu.Unlock()
		h := le.Uint32(b)
		buf := f.handles[h]
		if buf == nil {
			return EINVAL
		}
		delete(f.handles, h)
		d.putLocked(buf)
		return nil

	case 0x2d: // PRIME_HANDLE_TO_FD
		d.mu.Lock()
		buf := f.handles[le.Uint32(b)]
		if buf != nil {
			buf.refs++
		}
		d.mu.Unlock()
		if buf == nil {
			return ENOENT
		}
		file := NewFile(&kmsDmabuf{d: d, buf: buf}, nil, O_RDWR, "/dmabuf:")
		fd, err := t.FDs().Install(file, 0, le.Uint32(b[4:])&O_CLOEXEC != 0, t.P.fdLimit())
		if err != nil {
			return err
		}
		le.PutUint32(b[8:], uint32(fd))
		return nil

	case 0x2e: // PRIME_FD_TO_HANDLE
		file, err := t.FDs().Get(int(int32(le.Uint32(b[8:]))))
		if err != nil {
			return err
		}
		defer file.DecRef()
		db, ok := file.Ops.(*kmsDmabuf)
		if !ok || db.d != d {
			return EINVAL
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		db.buf.refs++
		le.PutUint32(b, f.addHandleLocked(db.buf))
		return nil

	case 0x45: // DRM_IOCTL_VIRTGPU_RESOURCE_INFO, which vkms has not: the
		// goldfish decoders name the buffer to decode into by it
		// (videoFrame).
		d.mu.Lock()
		defer d.mu.Unlock()
		buf := f.handles[le.Uint32(b)]
		if buf == nil {
			return ENOENT
		}
		le.PutUint32(b[4:], buf.res)
		le.PutUint32(b[8:], uint32(buf.size))
		le.PutUint32(b[12:], 0)
		return nil

	case 0x3a: // WAIT_VBLANK
		return f.waitVblank(t, b)

	case 0xa0: // MODE_GETRESOURCES
		d.mu.Lock()
		var fbs []uint32
		for id, fb := range d.fbs {
			if fb.owner == f {
				fbs = append(fbs, id)
			}
		}
		d.mu.Unlock()
		lists := [][]uint32{fbs, {kmsCRTC}, {kmsConnector}, {kmsEncoder}}
		for i, ids := range lists {
			if err := putIDs(t, le.Uint64(b[8*i:]), le.Uint32(b[32+4*i:]), ids); err != nil {
				return err
			}
			le.PutUint32(b[32+4*i:], uint32(len(ids)))
		}
		le.PutUint32(b[48:], 1)
		le.PutUint32(b[52:], 8192)
		le.PutUint32(b[56:], 1)
		le.PutUint32(b[60:], 8192)
		return nil

	case 0xa1: // MODE_GETCRTC
		if le.Uint32(b[12:]) != kmsCRTC {
			return ENOENT
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		st := &d.state
		le.PutUint32(b[8:], 0)
		var fb uint32
		if st.fb != nil {
			fb = st.fb.id
		}
		le.PutUint32(b[16:], fb)
		le.PutUint32(b[20:], st.src[0]>>16)
		le.PutUint32(b[24:], st.src[1]>>16)
		le.PutUint32(b[28:], 256) // gamma_size
		if st.mode != nil && st.active {
			le.PutUint32(b[32:], 1)
			copy(b[36:36+modeInfoSize], st.mode.data)
		} else {
			le.PutUint32(b[32:], 0)
			clear(b[36 : 36+modeInfoSize])
		}
		return nil

	case 0xa2: // MODE_SETCRTC
		return f.setCRTC(t, b)

	case 0xa3, 0xbb: // MODE_CURSOR, MODE_CURSOR2: there is no cursor plane
		return ENXIO

	case 0xa4, 0xa5: // MODE_GETGAMMA, MODE_SETGAMMA
		if le.Uint32(b) != kmsCRTC {
			return ENOENT
		}
		n := le.Uint32(b[4:])
		if n != 256 {
			return EINVAL
		}
		if nr == 0xa4 { // identity ramps
			ramp := make([]byte, 2*n)
			for i := range n {
				le.PutUint16(ramp[2*i:], uint16(i<<8|i))
			}
			for i := 0; i < 3; i++ {
				if err := t.P.MM.CopyOut(le.Uint64(b[8+8*i:]), ramp); err != nil {
					return EFAULT
				}
			}
		}
		return nil

	case 0xa6: // MODE_GETENCODER
		if le.Uint32(b) != kmsEncoder {
			return ENOENT
		}
		d.mu.Lock()
		crtc := uint32(0)
		if d.state.connCRTC {
			crtc = kmsCRTC
		}
		d.mu.Unlock()
		le.PutUint32(b[4:], 5) // DRM_MODE_ENCODER_VIRTUAL
		le.PutUint32(b[8:], crtc)
		le.PutUint32(b[12:], 1)
		le.PutUint32(b[16:], 0)
		return nil

	case 0xa7: // MODE_GETCONNECTOR
		return f.getConnector(t, b)

	case 0xaa: // MODE_GETPROPERTY
		return f.getProperty(t, b)

	case 0xab: // MODE_SETPROPERTY (of a connector)
		if le.Uint32(b[12:]) != kmsConnector {
			return ENOENT
		}
		return f.setProperty(objConnector, kmsConnector, le.Uint32(b[8:]), le.Uint64(b))

	case 0xac: // MODE_GETPROPBLOB
		d.mu.Lock()
		blob := d.blobs[le.Uint32(b)]
		d.mu.Unlock()
		if blob == nil {
			return ENOENT
		}
		if n := le.Uint32(b[4:]); n >= uint32(len(blob.data)) && le.Uint64(b[8:]) != 0 {
			if err := t.P.MM.CopyOut(le.Uint64(b[8:]), blob.data); err != nil {
				return EFAULT
			}
		}
		le.PutUint32(b[4:], uint32(len(blob.data)))
		return nil

	case 0xad: // MODE_GETFB
		d.mu.Lock()
		defer d.mu.Unlock()
		fb := d.fbs[le.Uint32(b)]
		if fb == nil {
			return ENOENT
		}
		bpp, depth := uint32(32), uint32(24)
		if fb.format == screen.ARGB8888 || fb.format == screen.ABGR8888 {
			depth = 32
		}
		le.PutUint32(b[4:], fb.width)
		le.PutUint32(b[8:], fb.height)
		le.PutUint32(b[12:], fb.pitch)
		le.PutUint32(b[16:], bpp)
		le.PutUint32(b[20:], depth)
		le.PutUint32(b[24:], 0) // no handle: as for a process without CAP_SYS_ADMIN
		return nil

	case 0xae: // MODE_ADDFB
		var format uint32
		switch bpp, depth := le.Uint32(b[16:]), le.Uint32(b[20:]); {
		case bpp == 32 && depth == 24:
			format = screen.XRGB8888
		case bpp == 32 && depth == 32:
			format = screen.ARGB8888
		default:
			return EINVAL
		}
		id, err := f.addFB(le.Uint32(b[24:]), format, le.Uint32(b[4:]), le.Uint32(b[8:]), le.Uint32(b[12:]), 0)
		if err != nil {
			return err
		}
		le.PutUint32(b, id)
		return nil

	case 0xb8: // MODE_ADDFB2
		flags := le.Uint32(b[16:])
		if flags&^2 != 0 || flags&2 != 0 && le.Uint64(b[72:]) != 0 { // only DRM_MODE_FB_MODIFIERS, linear
			return EINVAL
		}
		for i := 1; i < 4; i++ {
			if le.Uint32(b[20+4*i:]) != 0 {
				return EINVAL // one plane only
			}
		}
		id, err := f.addFB(le.Uint32(b[20:]), le.Uint32(b[12:]), le.Uint32(b[4:]), le.Uint32(b[8:]), le.Uint32(b[36:]), le.Uint32(b[52:]))
		if err != nil {
			return err
		}
		le.PutUint32(b, id)
		return nil

	case 0xce: // MODE_GETFB2
		d.mu.Lock()
		defer d.mu.Unlock()
		fb := d.fbs[le.Uint32(b)]
		if fb == nil {
			return ENOENT
		}
		clear(b[4:104])
		le.PutUint32(b[4:], fb.width)
		le.PutUint32(b[8:], fb.height)
		le.PutUint32(b[12:], fb.format)
		le.PutUint32(b[36:], fb.pitch)
		le.PutUint32(b[52:], fb.offset)
		return nil

	case 0xaf: // MODE_RMFB
		id := le.Uint32(b)
		d.mu.Lock()
		fb := d.fbs[id]
		if fb == nil || fb.owner != f {
			d.mu.Unlock()
			return ENOENT
		}
		delete(d.fbs, id)
		d.mu.Unlock()
		d.dropFBs([]*kmsFB{fb})
		return nil

	case 0xb0: // MODE_PAGE_FLIP
		return f.pageFlip(t, b)

	case 0xb1: // MODE_DIRTYFB: show the buffer again (front-buffer rendering)
		d.mu.Lock()
		defer d.mu.Unlock()
		fb := d.fbs[le.Uint32(b)]
		if fb == nil {
			return ENOENT
		}
		if d.state.fb == fb && d.pending == nil {
			d.scr.Show(d.frameLocked(&d.state))
		}
		return nil

	case 0xb2: // MODE_CREATE_DUMB
		h, w, bpp := le.Uint32(b[0:]), le.Uint32(b[4:]), le.Uint32(b[8:])
		if w == 0 || h == 0 || bpp == 0 || bpp > 32 || bpp%8 != 0 || le.Uint32(b[12:]) != 0 {
			return EINVAL
		}
		if w > 8192 || h > 8192 {
			// No picture: a buffer of bytes, as gralloc makes a BLOB (a
			// camera's JPEG: R8 of its size by 1). It is no screen's, so its
			// memory is laid out in rows of 4096 bytes, which the host takes;
			// the guest has it as one linear buffer of the pitch it asked.
			pitch := uint64(w) * uint64(bpp/8)
			size := pitch * uint64(h)
			if size > kmsMaxBlob {
				return EINVAL
			}
			rows := (size + 4095) / 4096
			buf, err := d.newBuffer(1024, uint32(rows), 4096, rows*4096)
			if err != nil {
				return err
			}
			d.mu.Lock()
			handle := f.addHandleLocked(buf)
			d.mu.Unlock()
			le.PutUint32(b[16:], handle)
			le.PutUint32(b[20:], uint32(pitch))
			le.PutUint64(b[24:], size)
			return nil
		}
		// Rows of 256 bytes; where the GPU draws into the buffers (Venus),
		// those of its linear images (16 bytes on MoltenVK, 64 on Adreno):
		// an imported buffer must have the rows of the image. Linux's GPUs
		// (AMD's) want 256.
		align := uint32(256)
		if d.k.GPU && runtime.GOOS != "linux" {
			align = screen.GPUPitchAlign
		}
		pitch := (w*bpp/8 + align - 1) &^ (align - 1)
		if kmsDebug {
			fmt.Fprintf(os.Stderr, "kms: create dumb %dx%d bpp %d: pitch %d\n", w, h, bpp, pitch)
		}
		buf, err := d.newBuffer(pitch/4, h, pitch, uint64(pitch)*uint64(h)) // rows of 4-byte pixels for the IOSurface
		if err != nil {
			return err
		}
		d.mu.Lock()
		handle := f.addHandleLocked(buf)
		d.mu.Unlock()
		le.PutUint32(b[16:], handle)
		le.PutUint32(b[20:], pitch)
		le.PutUint64(b[24:], uint64(pitch)*uint64(h))
		return nil

	case 0xb3: // MODE_MAP_DUMB
		d.mu.Lock()
		defer d.mu.Unlock()
		buf := f.handles[le.Uint32(b)]
		if buf == nil {
			return ENOENT
		}
		le.PutUint64(b[8:], buf.off)
		return nil

	case 0xb4: // MODE_DESTROY_DUMB
		d.mu.Lock()
		defer d.mu.Unlock()
		h := le.Uint32(b)
		buf := f.handles[h]
		if buf == nil {
			return ENOENT
		}
		delete(f.handles, h)
		d.putLocked(buf)
		return nil

	case 0xb5: // MODE_GETPLANERESOURCES
		var planes []uint32
		if f.universal {
			planes = []uint32{kmsPlane}
		}
		if err := putIDs(t, le.Uint64(b), le.Uint32(b[8:]), planes); err != nil {
			return err
		}
		le.PutUint32(b[8:], uint32(len(planes)))
		return nil

	case 0xb6: // MODE_GETPLANE
		if le.Uint32(b) != kmsPlane {
			return ENOENT
		}
		d.mu.Lock()
		crtc, fb := uint32(0), uint32(0)
		if d.state.planeCRTC {
			crtc = kmsCRTC
		}
		if d.state.fb != nil {
			fb = d.state.fb.id
		}
		d.mu.Unlock()
		le.PutUint32(b[4:], crtc)
		le.PutUint32(b[8:], fb)
		le.PutUint32(b[12:], 1) // possible_crtcs
		le.PutUint32(b[16:], 0)
		if err := putIDs(t, le.Uint64(b[24:]), le.Uint32(b[20:]), kmsFormats); err != nil {
			return err
		}
		le.PutUint32(b[20:], uint32(len(kmsFormats)))
		return nil

	case 0xb7: // MODE_SETPLANE
		return f.setPlane(t, b)

	case 0xb9: // MODE_OBJ_GETPROPERTIES
		props, err := f.objProps(le.Uint32(b[20:]), le.Uint32(b[24:]))
		if err != nil {
			return err
		}
		d.mu.Lock()
		vals := make([]uint64, len(props))
		for i, p := range props {
			vals[i] = d.propValueLocked(le.Uint32(b[20:]), p)
		}
		d.mu.Unlock()
		n := le.Uint32(b[16:])
		if err := putIDs(t, le.Uint64(b), n, props); err != nil {
			return err
		}
		if err := putU64s(t, le.Uint64(b[8:]), n, vals); err != nil {
			return err
		}
		le.PutUint32(b[16:], uint32(len(props)))
		return nil

	case 0xba: // MODE_OBJ_SETPROPERTY
		return f.setProperty(le.Uint32(b[16:]), le.Uint32(b[12:]), le.Uint32(b[8:]), le.Uint64(b))

	case 0xbc: // MODE_ATOMIC
		return f.atomicCommit(t, b)

	case 0xbd: // MODE_CREATEPROPBLOB
		n := le.Uint32(b[8:])
		if n == 0 || n > 64<<10 {
			return EINVAL
		}
		data := make([]byte, n)
		if err := t.P.MM.CopyIn(le.Uint64(b), data); err != nil {
			return EFAULT
		}
		d.mu.Lock()
		blob := d.newBlobLocked(f, data)
		d.mu.Unlock()
		le.PutUint32(b[12:], blob.id)
		return nil

	case 0xbe: // MODE_DESTROYPROPBLOB
		d.mu.Lock()
		defer d.mu.Unlock()
		blob := d.blobs[le.Uint32(b)]
		if blob == nil || blob.owner != f {
			return EPERM
		}
		delete(d.blobs, blob.id)
		return nil
	}
	t.P.k.Unsupported(fmt.Sprintf("kms ioctl %#x", nr))
	return EINVAL
}

func (d *kmsDevice) newBlobLocked(owner *kmsFile, data []byte) *kmsBlob {
	d.nextID++
	b := &kmsBlob{id: d.nextID, owner: owner, data: data}
	d.blobs[b.id] = b
	return b
}

// formatOK says whether the plane takes format.
func formatOK(format uint32) bool {
	for _, x := range kmsFormats {
		if x == format {
			return true
		}
	}
	return false
}

func (f *kmsFile) addFB(handle, format, width, height, pitch, offset uint32) (uint32, error) {
	d := f.d
	if !formatOK(format) || width == 0 || height == 0 || width > 8192 || height > 8192 || pitch < 4*width {
		return 0, EINVAL
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	buf := f.handles[handle]
	if buf == nil {
		return 0, ENOENT
	}
	if uint64(offset)+uint64(pitch)*uint64(height-1)+4*uint64(width) > buf.size || offset%4 != 0 {
		return 0, EINVAL
	}
	buf.refs++
	d.nextID++
	fb := &kmsFB{id: d.nextID, owner: f, buf: buf, format: format, width: width, height: height, pitch: pitch, offset: offset, handle: handle}
	d.fbs[fb.id] = fb
	return fb.id, nil
}

func (f *kmsFile) getConnector(t *Thread, b []byte) error {
	le := binary.LittleEndian
	d := f.d
	if le.Uint32(b[48:]) != kmsConnector {
		return ENOENT
	}
	props, _ := f.objProps(kmsConnector, objConnector)
	d.mu.Lock()
	vals := make([]uint64, len(props))
	for i, p := range props {
		vals[i] = d.propValueLocked(kmsConnector, p)
	}
	enc := uint32(0)
	if d.state.connCRTC {
		enc = kmsEncoder
	}
	d.mu.Unlock()
	if n := le.Uint32(b[32:]); n >= 1 && le.Uint64(b[8:]) != 0 {
		if err := t.P.MM.CopyOut(le.Uint64(b[8:]), d.modeB); err != nil {
			return EFAULT
		}
	}
	np := le.Uint32(b[36:])
	if err := putIDs(t, le.Uint64(b[16:]), np, props); err != nil {
		return err
	}
	if err := putU64s(t, le.Uint64(b[24:]), np, vals); err != nil {
		return err
	}
	if err := putIDs(t, le.Uint64(b[0:]), le.Uint32(b[40:]), []uint32{kmsEncoder}); err != nil {
		return err
	}
	m := d.scr.Mode
	dpi := max(m.DPI, 1)
	le.PutUint32(b[32:], 1)
	le.PutUint32(b[36:], uint32(len(props)))
	le.PutUint32(b[40:], 1)
	le.PutUint32(b[44:], enc)
	le.PutUint32(b[52:], 15) // DRM_MODE_CONNECTOR_VIRTUAL
	le.PutUint32(b[56:], 1)
	le.PutUint32(b[60:], 1) // connected
	le.PutUint32(b[64:], uint32(m.Width*254/dpi/10))
	le.PutUint32(b[68:], uint32(m.Height*254/dpi/10))
	le.PutUint32(b[72:], 1) // subpixel unknown
	return nil
}

// objProps are the properties of an object that the file sees.
func (f *kmsFile) objProps(id, typ uint32) ([]uint32, error) {
	var all []uint32
	switch {
	case id == kmsPlane && typ == objPlane:
		all = planeProps
	case id == kmsCRTC && typ == objCRTC:
		all = crtcProps
	case id == kmsConnector && typ == objConnector:
		all = connectorProps
	default:
		return nil, ENOENT
	}
	var props []uint32
	for _, p := range all {
		if kmsProps[p].flags&propAtomic == 0 || f.atomic {
			props = append(props, p)
		}
	}
	return props, nil
}

func (d *kmsDevice) propValueLocked(obj, p uint32) uint64 {
	st := &d.state
	b2u := func(b bool, v uint64) uint64 {
		if b {
			return v
		}
		return 0
	}
	switch p {
	case propType:
		return 1
	case propFBID:
		if st.fb != nil {
			return uint64(st.fb.id)
		}
		return 0
	case propCRTCID:
		if obj == kmsConnector {
			return b2u(st.connCRTC, kmsCRTC)
		}
		return b2u(st.planeCRTC, kmsCRTC)
	case propSrcX, propSrcY, propSrcW, propSrcH:
		return uint64(st.src[p-propSrcX])
	case propCrtcX, propCrtcY, propCrtcW, propCrtcH:
		return uint64(st.dst[p-propCrtcX])
	case propInFence:
		return s64(-1)
	case propActive:
		return b2u(st.active, 1)
	case propModeID:
		if st.mode != nil {
			return uint64(st.mode.id)
		}
		return 0
	case propDPMS:
		return st.dpms
	}
	return 0
}

func (f *kmsFile) getProperty(t *Thread, b []byte) error {
	le := binary.LittleEndian
	id := le.Uint32(b[16:])
	p, ok := kmsProps[id]
	if !ok {
		return ENOENT
	}
	clear(b[24:56])
	copy(b[24:55], p.name)
	le.PutUint32(b[20:], p.flags)
	nv, ne := le.Uint32(b[56:]), le.Uint32(b[60:])
	vals := p.values
	if len(p.enums) > 0 {
		vals = nil
		blobs := make([]byte, 40*len(p.enums))
		for i, e := range p.enums {
			vals = append(vals, e.value)
			le.PutUint64(blobs[40*i:], e.value)
			copy(blobs[40*i+8:40*i+39], e.name)
		}
		if ne >= uint32(len(p.enums)) && le.Uint64(b[8:]) != 0 {
			if err := t.P.MM.CopyOut(le.Uint64(b[8:]), blobs); err != nil {
				return EFAULT
			}
		}
		le.PutUint32(b[60:], uint32(len(p.enums)))
	} else {
		le.PutUint32(b[60:], 0)
	}
	if err := putU64s(t, le.Uint64(b[0:]), nv, vals); err != nil {
		return err
	}
	le.PutUint32(b[56:], uint32(len(vals)))
	return nil
}

// setProperty is the legacy property interface: DPMS only.
func (f *kmsFile) setProperty(typ, obj, prop uint32, v uint64) error {
	if typ != objConnector || obj != kmsConnector {
		if _, err := f.objProps(obj, typ); err != nil {
			return err
		}
		return EINVAL
	}
	if prop != propDPMS || v > 3 {
		return EINVAL
	}
	f.d.mu.Lock()
	f.d.state.dpms = v
	f.d.mu.Unlock()
	return nil
}

// fullScreen is the plane covering the whole mode from (x, y) of fb.
func (d *kmsDevice) fullScreen(st *kmsState, x, y uint32) {
	w, h := modeSize(d.modeB)
	st.src = [4]uint32{x << 16, y << 16, uint32(w) << 16, uint32(h) << 16}
	st.dst = [4]int64{0, 0, int64(w), int64(h)}
}

// checkLocked says whether st is a state the hardware takes.
func (d *kmsDevice) checkLocked(st *kmsState) error {
	if st.active && (st.mode == nil || !st.connCRTC) {
		return EINVAL
	}
	if st.mode != nil {
		if len(st.mode.data) != modeInfoSize {
			return EINVAL
		}
		w, h := modeSize(st.mode.data)
		if mw, mh := modeSize(d.modeB); w != mw || h != mh {
			return EINVAL
		}
	}
	if (st.fb != nil) != st.planeCRTC {
		return EINVAL
	}
	if st.fb != nil {
		if !st.active {
			return EINVAL
		}
		w, h := modeSize(d.modeB)
		if st.dst != [4]int64{0, 0, int64(w), int64(h)} { // the primary plane cannot move
			return EINVAL
		}
		fb := st.fb
		sx, sy, sw, sh := uint64(st.src[0]), uint64(st.src[1]), uint64(st.src[2]), uint64(st.src[3])
		if sw == 0 || sh == 0 || sx+sw > uint64(fb.width)<<16 || sy+sh > uint64(fb.height)<<16 ||
			sx&0xffff != 0 || sy&0xffff != 0 || sw&0xffff != 0 || sh&0xffff != 0 {
			return EINVAL
		}
	}
	return nil
}

// frameLocked is what st shows.
func (d *kmsDevice) frameLocked(st *kmsState) *screen.Frame {
	if !st.active || st.fb == nil || st.fb.buf.sb == nil || st.dpms != 0 {
		return nil
	}
	fb := st.fb
	x, y := st.src[0]>>16, st.src[1]>>16
	return &screen.Frame{
		Buffer: fb.buf.sb, Format: fb.format, Width: st.src[2] >> 16, Height: st.src[3] >> 16,
		Pitch: fb.pitch, Offset: fb.offset + y*fb.pitch + 4*x,
	}
}

// applyLocked makes st the state and sends its frame to the screen. The
// caller made sure that nothing is pending.
func (d *kmsDevice) applyLocked(st kmsState, c *kmsCommit) {
	d.state = st
	if st.fb != nil {
		st.fb.buf.refs++ // until the flip is done: the buffer is shown
	}
	c.frame = d.frameLocked(&st)
	c.done = make(chan struct{})
	d.pending = c
	go d.flip(c, st.fb)
}

// flip shows c's frame and completes c at the next vblank.
func (d *kmsDevice) flip(c *kmsCommit, fb *kmsFB) {
	if c.inFence != nil {
		c.inFence.wait()
	}
	<-d.scr.Show(c.frame)
	now := time.Now()
	seq := d.seqAt(now) + 1
	time.Sleep(time.Until(d.vblankTime(seq)))
	d.mu.Lock()
	d.pending = nil
	if c.event && c.file != nil {
		c.file.eventLocked(2, c.userData, seq)
	}
	if fb != nil {
		d.putLocked(fb.buf)
	}
	d.mu.Unlock()
	if c.outFence != nil {
		c.outFence.signal()
	}
	close(c.done)
}

// commit applies st, waiting first for a commit that is still pending
// unless nonblock (then EBUSY), and for st to be on the screen if wait.
func (f *kmsFile) commit(t *Thread, st kmsState, c *kmsCommit, nonblock, wait bool) error {
	d := f.d
	d.mu.Lock()
	for d.pending != nil {
		if nonblock {
			d.mu.Unlock()
			return EBUSY
		}
		p := d.pending
		d.mu.Unlock()
		if err := t.Block(p.done, -1); err == EINTR {
			return ERESTARTSYS // nothing done yet
		}
		d.mu.Lock()
	}
	if err := d.checkLocked(&st); err != nil {
		d.mu.Unlock()
		return err
	}
	c.file = f
	d.applyLocked(st, c)
	done := c.done
	d.mu.Unlock()
	if wait {
		// The commit is made: it is not undone for a signal, and the
		// program sees its effect when the call returns (a page flip
		// right after it is not EBUSY). A signal (Go's preemption, say)
		// waits for the flip, which takes a frame or two.
		for !closed(done) {
			if t.Block(done, -1) == EINTR {
				<-done
			}
		}
	}
	return nil
}

func closed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (f *kmsFile) setCRTC(t *Thread, b []byte) error {
	le := binary.LittleEndian
	d := f.d
	if le.Uint32(b[12:]) != kmsCRTC {
		return ENOENT
	}
	d.mu.Lock()
	st := d.state
	d.mu.Unlock()
	if le.Uint32(b[32:]) == 0 { // mode_valid: no, so off
		st = kmsState{dpms: st.dpms}
		return f.commit(t, st, &kmsCommit{}, false, true)
	}
	n := le.Uint32(b[8:])
	if n != 1 {
		return EINVAL
	}
	var conn [4]byte
	if err := t.P.MM.CopyIn(le.Uint64(b[0:]), conn[:]); err != nil {
		return EFAULT
	}
	if le.Uint32(conn[:]) != kmsConnector {
		return ENOENT
	}
	mode := append([]byte(nil), b[36:36+modeInfoSize]...)
	if fbID := le.Uint32(b[16:]); fbID != 0xffffffff {
		d.mu.Lock()
		fb := d.fbs[fbID]
		d.mu.Unlock()
		if fb == nil {
			return ENOENT
		}
		st.fb = fb
	}
	if st.fb == nil {
		return EINVAL
	}
	d.mu.Lock()
	if st.mode == nil || string(st.mode.data) != string(mode) {
		st.mode = d.newBlobLocked(nil, mode)
	}
	d.mu.Unlock()
	st.active, st.planeCRTC, st.connCRTC = true, true, true
	d.fullScreen(&st, le.Uint32(b[20:]), le.Uint32(b[24:]))
	return f.commit(t, st, &kmsCommit{}, false, true)
}

func (f *kmsFile) setPlane(t *Thread, b []byte) error {
	le := binary.LittleEndian
	d := f.d
	if le.Uint32(b[0:]) != kmsPlane {
		return ENOENT
	}
	d.mu.Lock()
	st := d.state
	fb := d.fbs[le.Uint32(b[8:])]
	d.mu.Unlock()
	if le.Uint32(b[8:]) == 0 {
		st.fb, st.planeCRTC = nil, false
		return f.commit(t, st, &kmsCommit{}, false, true)
	}
	if fb == nil {
		return ENOENT
	}
	if le.Uint32(b[4:]) != kmsCRTC {
		return EINVAL
	}
	st.fb, st.planeCRTC = fb, true
	st.dst = [4]int64{int64(int32(le.Uint32(b[16:]))), int64(int32(le.Uint32(b[20:]))), int64(le.Uint32(b[24:])), int64(le.Uint32(b[28:]))}
	st.src = [4]uint32{le.Uint32(b[32:]), le.Uint32(b[36:]), le.Uint32(b[44:]), le.Uint32(b[40:])} // src_h comes before src_w
	return f.commit(t, st, &kmsCommit{}, false, true)
}

func (f *kmsFile) pageFlip(t *Thread, b []byte) error {
	le := binary.LittleEndian
	d := f.d
	if le.Uint32(b[0:]) != kmsCRTC {
		return ENOENT
	}
	flags := le.Uint32(b[8:])
	if flags&^1 != 0 { // only DRM_MODE_PAGE_FLIP_EVENT
		return EINVAL
	}
	d.mu.Lock()
	st := d.state
	fb := d.fbs[le.Uint32(b[4:])]
	d.mu.Unlock()
	if fb == nil {
		return ENOENT
	}
	if !st.active || st.fb == nil {
		return EINVAL
	}
	if fb.width != st.fb.width || fb.height != st.fb.height || fb.format != st.fb.format {
		return EINVAL
	}
	st.fb = fb
	return f.commit(t, st, &kmsCommit{event: flags&1 != 0, userData: le.Uint64(b[16:])}, true, false)
}

func (f *kmsFile) atomicCommit(t *Thread, b []byte) error {
	const (
		flipEvent    = 0x1
		testOnly     = 0x100
		nonblock     = 0x200
		allowModeset = 0x400
	)
	le := binary.LittleEndian
	d := f.d
	flags, nobj := le.Uint32(b[0:]), le.Uint32(b[4:])
	if !f.atomic || flags&^(flipEvent|testOnly|nonblock|allowModeset) != 0 || flags&testOnly != 0 && flags&flipEvent != 0 || nobj > 16 {
		return EINVAL
	}
	objs := make([]byte, 4*nobj)
	counts := make([]byte, 4*nobj)
	if err := t.P.MM.CopyIn(le.Uint64(b[8:]), objs); err != nil {
		return EFAULT
	}
	if err := t.P.MM.CopyIn(le.Uint64(b[16:]), counts); err != nil {
		return EFAULT
	}
	total := uint32(0)
	for i := range nobj {
		total += le.Uint32(counts[4*i:])
	}
	if total > 256 {
		return EINVAL
	}
	props := make([]byte, 4*total)
	vals := make([]byte, 8*total)
	if err := t.P.MM.CopyIn(le.Uint64(b[24:]), props); err != nil {
		return EFAULT
	}
	if err := t.P.MM.CopyIn(le.Uint64(b[32:]), vals); err != nil {
		return EFAULT
	}

	d.mu.Lock()
	old := d.state
	st := old
	c := &kmsCommit{event: flags&flipEvent != 0, userData: le.Uint64(b[48:])}
	var outPtr uint64
	k := uint32(0)
	var err error
	for i := range nobj {
		obj := le.Uint32(objs[4*i:])
		for range le.Uint32(counts[4*i:]) {
			p, v := le.Uint32(props[4*k:]), le.Uint64(vals[8*k:])
			k++
			if err == nil {
				err = d.setAtomicLocked(t, &st, c, &outPtr, obj, p, v)
			}
		}
	}
	d.mu.Unlock()
	if err != nil {
		return err
	}
	modeset := st.active != old.active || st.mode != old.mode && (st.mode == nil || old.mode == nil || string(st.mode.data) != string(old.mode.data)) || st.connCRTC != old.connCRTC
	if modeset && flags&allowModeset == 0 {
		return EINVAL
	}
	if c.event && !st.active {
		return EINVAL
	}
	if flags&testOnly != 0 {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.checkLocked(&st)
	}
	if outPtr != 0 {
		c.outFence = &gpuFence{k: d.k, kind: fenceKMS}
		fd, err := t.FDs().Install(NewFile(c.outFence, nil, O_RDWR, "anon_inode:sync_file"), 0, true, t.P.fdLimit())
		if err != nil {
			return err
		}
		var fdb [4]byte
		le.PutUint32(fdb[:], uint32(fd))
		if err := t.P.MM.CopyOut(outPtr, fdb[:]); err != nil {
			t.FDs().Close(fd)
			return EFAULT
		}
	}
	return f.commit(t, st, c, flags&nonblock != 0, flags&nonblock == 0)
}

func (d *kmsDevice) setAtomicLocked(t *Thread, st *kmsState, c *kmsCommit, outPtr *uint64, obj, p uint32, v uint64) error {
	var list []uint32
	switch obj {
	case kmsPlane:
		list = planeProps
	case kmsCRTC:
		list = crtcProps
	case kmsConnector:
		list = connectorProps
	default:
		return ENOENT
	}
	found := false
	for _, x := range list {
		found = found || x == p
	}
	if !found || kmsProps[p].flags&propImmutable != 0 {
		return EINVAL
	}
	switch p {
	case propFBID:
		if v == 0 {
			st.fb = nil
			return nil
		}
		fb := d.fbs[uint32(v)]
		if fb == nil || v>>32 != 0 {
			return EINVAL
		}
		st.fb = fb
	case propCRTCID:
		if v != 0 && v != kmsCRTC {
			return EINVAL
		}
		if obj == kmsConnector {
			st.connCRTC = v != 0
		} else {
			st.planeCRTC = v != 0
		}
	case propSrcX, propSrcY, propSrcW, propSrcH:
		if v>>32 != 0 {
			return EINVAL
		}
		st.src[p-propSrcX] = uint32(v)
	case propCrtcX, propCrtcY:
		st.dst[p-propCrtcX] = int64(int32(v))
	case propCrtcW, propCrtcH:
		if v > 1<<31-1 {
			return EINVAL
		}
		st.dst[p-propCrtcX] = int64(v)
	case propInFence:
		fd := int64(v)
		if fd == -1 {
			c.inFence = nil
			return nil
		}
		file, err := t.FDs().Get(int(fd))
		if err != nil {
			return EINVAL
		}
		defer file.DecRef()
		fence, ok := file.Ops.(*gpuFence)
		if !ok {
			return EINVAL
		}
		c.inFence = fence
	case propActive:
		if v > 1 {
			return EINVAL
		}
		st.active = v == 1
	case propModeID:
		if v == 0 {
			st.mode = nil
			return nil
		}
		blob := d.blobs[uint32(v)]
		if blob == nil || len(blob.data) != modeInfoSize {
			return EINVAL
		}
		st.mode = blob
	case propOutFence:
		*outPtr = v
	case propDPMS:
		if v > 3 {
			return EINVAL
		}
		st.dpms = v
	}
	return nil
}

func (f *kmsFile) waitVblank(t *Thread, b []byte) error {
	const (
		relative   = 0x1
		event      = 0x4000000
		nextOnMiss = 0x10000000
		highCRTC   = 0x3e
		secondary  = 0x20000000
		flipFlag   = 0x8000000
	)
	le := binary.LittleEndian
	d := f.d
	typ, seq := le.Uint32(b[0:]), le.Uint32(b[4:])
	if typ&(highCRTC|secondary) != 0 || typ&^(relative|event|nextOnMiss|flipFlag) != 0 {
		return EINVAL
	}
	d.mu.Lock()
	active := d.state.active
	d.mu.Unlock()
	if !active {
		return EINVAL
	}
	cur := d.seqAt(time.Now())
	target := seq
	if typ&relative != 0 {
		target = cur + seq
	}
	if typ&nextOnMiss != 0 && int32(target-cur) <= 0 {
		target = cur + 1
	}
	if typ&event != 0 {
		userData := le.Uint64(b[8:])
		time.AfterFunc(time.Until(d.vblankTime(target)), func() {
			d.mu.Lock()
			f.eventLocked(1, userData, target)
			d.mu.Unlock()
		})
		le.PutUint32(b[0:], typ)
		le.PutUint32(b[4:], target)
		return nil
	}
	if wait := time.Until(d.vblankTime(target)); wait > 0 {
		if err := t.Block(nil, wait); err == EINTR {
			return ERESTARTSYS
		}
	}
	now := d.k.monoNow()
	le.PutUint32(b[0:], typ)
	le.PutUint32(b[4:], target)
	le.PutUint64(b[8:], uint64(now/time.Second))
	le.PutUint64(b[16:], uint64(now%time.Second/time.Microsecond))
	return nil
}

// videoFrame writes a decoded picture (NV12, its planes as the decoder gave
// them) into the dumb buffer that RESOURCE_INFO named res, as minigbm lays
// out NV12 in a dumb buffer: rows of the buffer's pitch, the chroma after h
// of them. It reports false if there is no such buffer or the picture does
// not fit.
func (d *kmsDevice) videoFrame(res uint32, f *hwmediacodec.Frame) bool {
	w, h := f.Width, f.Height
	d.mu.Lock()
	var buf *kmsBuffer
	for _, b := range d.bufs {
		if b.res == res {
			buf = b
			break
		}
	}
	if buf != nil {
		buf.refs++
	}
	d.mu.Unlock()
	if buf == nil {
		return false
	}
	defer func() {
		d.mu.Lock()
		d.putLocked(buf)
		d.mu.Unlock()
	}()
	pitch := int(buf.pitch)
	if pitch < w || uint64(pitch)*uint64(h+h/2) > buf.size || !nv12Fits(f, w, h) {
		return false
	}
	off := 0
	for p, rows := range []int{h, h / 2} {
		src, s := f.Planes[p], f.Strides[p]
		if s == pitch {
			// One write for the plane: what is past w in a row lands in
			// the buffer's own padding.
			if buf.obj.WriteAt(src[:s*(rows-1)+w], uint64(off)) != nil {
				return false
			}
		} else {
			for r := 0; r < rows; r++ {
				if buf.obj.WriteAt(src[r*s:r*s+w], uint64(off+r*pitch)) != nil {
					return false
				}
			}
		}
		off += rows * pitch
	}
	return true
}

// gfMediaRender is how the goldfish decoders draw into the guest's buffers:
// those of the screen's KMS device.
func (k *Kernel) gfMediaRender() gfRender {
	if k.kms == nil {
		return nil
	}
	return k.kms.videoFrame
}

// kmsDmabuf is a dma-buf of a dumb buffer.
type kmsDmabuf struct {
	fileBase
	d   *kmsDevice
	buf *kmsBuffer
	q   WaitQueue
}

func (x *kmsDmabuf) Queue() *WaitQueue            { return &x.q }
func (x *kmsDmabuf) Readiness(mask uint32) uint32 { return (POLLIN | POLLOUT) & mask }
func (x *kmsDmabuf) Stat(*File) (Stat, error) {
	return Stat{Mode: S_IFREG | 0o600, Size: int64(x.buf.size)}, nil
}
func (x *kmsDmabuf) Seek(_ *File, off int64, whence int) (int64, error) {
	return dmabufSeek(off, whence, x.buf.size)
}
func (x *kmsDmabuf) Release() {
	x.d.mu.Lock()
	x.d.putLocked(x.buf)
	x.d.mu.Unlock()
}
func (x *kmsDmabuf) Mmap(off, length uint64) (*mm.SharedObject, uint64, error) {
	if off+length > x.buf.w.Size {
		return nil, 0, EINVAL
	}
	return x.buf.obj, off, nil
}

// bootParam is a boot parameter of Android's image (/bootconfig), "" if it
// has none.
func (k *Kernel) bootParam(name string) string {
	k.bootParamsOnce.Do(func() {
		k.bootParams = map[string]string{}
		b, _ := k.readFile("/bootconfig")
		for _, l := range strings.Split(string(b), "\n") {
			if key, v, ok := strings.Cut(l, "="); ok {
				k.bootParams[strings.TrimSpace(key)] = strings.Trim(strings.TrimSpace(v), `"`)
			}
		}
	})
	return k.bootParams[name]
}
