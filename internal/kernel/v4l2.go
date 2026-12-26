package kernel

import (
	"encoding/binary"
	"fmt"

	"github.com/shibukawa/hwmediacodec"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vfs"
	"github.com/shibukawa/bacon/internal/video"
)

// The video codec devices: a decoder and an encoder with the V4L2
// memory-to-memory interface, at the numbers they have on a Raspberry Pi.
// This file translates ioctls; v4l2m2m.go does the work.

const (
	videoMajor   = 81
	videoDecoder = 10 // /dev/video10
	videoEncoder = 11 // /dev/video11

	typeCapture = 9 // V4L2_BUF_TYPE_VIDEO_CAPTURE_MPLANE
	typeOutput  = 10

	memoryMmap = 1
)

// setupVideo creates the device nodes and what libudev needs to find them.
func (k *Kernel) setupVideo(dev, sys *vfs.Inode) {
	k.video = map[*vidFile]struct{}{}
	class := vfs.NewInode(sys.FS, S_IFDIR|0o555)
	sys.Child("class").SetChild("video4linux", class)
	sysDev, char := vfs.NewInode(sys.FS, S_IFDIR|0o555), vfs.NewInode(sys.FS, S_IFDIR|0o555)
	sys.SetChild("dev", sysDev)
	sysDev.SetChild("char", char)
	for _, d := range []struct {
		name, title string
		minor       uint32
	}{{"video10", "bacon decoder", videoDecoder}, {"video11", "bacon encoder", videoEncoder}} {
		n := vfs.NewInode(dev.FS, S_IFCHR|0o666)
		n.Rdev = vfs.Mkdev(videoMajor, d.minor)
		n.GID = 44 // "video" in Debian's and Ubuntu's /etc/group
		dev.SetChild(d.name, n)

		dir := vfs.NewInode(sys.FS, S_IFDIR|0o555)
		class.SetChild(d.name, dir)
		for name, text := range map[string]string{
			"name":   d.title + "\n",
			"dev":    itoa(videoMajor) + ":" + itoa(int(d.minor)) + "\n",
			"uevent": "MAJOR=" + itoa(videoMajor) + "\nMINOR=" + itoa(int(d.minor)) + "\nDEVNAME=" + d.name + "\n",
		} {
			dir.SetChild(name, genText(func() string { return text }))
		}
		link := func(dir *vfs.Inode, name, target string) {
			n := vfs.NewInode(sys.FS, S_IFLNK|0o777)
			n.Target = target
			dir.SetChild(name, n)
		}
		link(dir, "subsystem", "/sys/class/video4linux")
		link(char, itoa(videoMajor)+":"+itoa(int(d.minor)), "/sys/class/video4linux/"+d.name)
	}
}

// CloseVideo ends all codec sessions' access to guest memory. It must run
// before that goes away.
func (k *Kernel) CloseVideo() {
	k.closeCameras()
	if k.gnss != nil {
		k.gnss.stop() // not guest memory, but the host's service goes with the container
	}
	k.mu.Lock()
	var open []*vidFile
	for f := range k.video {
		open = append(open, f)
	}
	k.mu.Unlock()
	for _, f := range open {
		f.v.close()
	}
}

// vidFile is an open video device.
type vidFile struct {
	fileBase
	k *Kernel
	v *vidM2M
	q WaitQueue
}

func (k *Kernel) openVideo(minor uint32) (FileOps, error) {
	if minor != videoDecoder && minor != videoEncoder {
		return nil, ENXIO
	}
	f := &vidFile{k: k}
	f.v = newVidM2M(minor == videoEncoder, k.M.Mem, func(s string, a ...any) { k.Unsupported(fmt.Sprintf(s, a...)) }, f.q.Notify)
	k.mu.Lock()
	k.video[f] = struct{}{}
	k.mu.Unlock()
	return f, nil
}

func (f *vidFile) Release() {
	f.k.mu.Lock()
	delete(f.k.video, f)
	f.k.mu.Unlock()
	f.v.close()
}

func (f *vidFile) Queue() *WaitQueue { return &f.q }

func (f *vidFile) Readiness(mask uint32) uint32 {
	f.v.mu.Lock()
	defer f.v.mu.Unlock()
	return f.v.ready() & (mask | POLLERR)
}

func (f *vidFile) Read(t *Thread, _ *File, p []byte) (int, error)  { return 0, EINVAL }
func (f *vidFile) Write(t *Thread, _ *File, p []byte) (int, error) { return 0, EINVAL }

func (f *vidFile) Mmap(off, length uint64) (*mm.SharedObject, uint64, error) {
	f.v.mu.Lock()
	defer f.v.mu.Unlock()
	for _, q := range []*vidQueue{&f.v.out, &f.v.cap} {
		for _, b := range q.bufs {
			if b.off == off && length <= (uint64(b.size)+mm.PageSize-1)&^(mm.PageSize-1) {
				return b.mem, 0, nil
			}
		}
	}
	return nil, 0, EINVAL
}

// vidArgSize is the size of the argument of each ioctl.
var vidArgSize = map[uint64]int{
	0: 104, 2: 64, 4: 208, 5: 208, 8: 20, 9: 88, 15: 88, 17: 88, 18: 4, 19: 4, 21: 204, 22: 204,
	27: 8, 28: 8, 36: 68, 37: 44, 58: 44, 64: 208, 71: 32, 72: 32, 73: 32, 74: 44, 77: 40, 78: 40,
	89: 136, 90: 32, 91: 32, 94: 64, 95: 64, 96: 72, 97: 72, 103: 232,
}

func (f *vidFile) Ioctl(t *Thread, file *File, cmd, arg uint64) (uint64, error) {
	nr := cmd & 0xff
	size := vidArgSize[nr]
	if cmd>>8&0xff != 'V' || size == 0 || int(cmd>>16&0x3fff) != size {
		return 0, ENOTTY
	}
	m := t.P.MM
	b := make([]byte, size)
	if cmd>>30&1 != 0 { // the kernel reads the argument
		if err := m.CopyIn(arg, b); err != nil {
			return 0, EFAULT
		}
	}
	var err error
	switch nr {
	case 9, 15, 17: // QUERYBUF, QBUF, DQBUF
		err = f.buffer(t, file, nr, b)
	case 71, 72, 73: // G_EXT_CTRLS, S_EXT_CTRLS, TRY_EXT_CTRLS
		err = f.extControls(t, nr, b)
		if err != nil {
			m.CopyOut(arg, b) // error_idx
		}
	case 89: // DQEVENT
		err = f.event(t, file, b)
	default:
		err = f.ioctl(nr, b)
	}
	if err != nil {
		return 0, err
	}
	if cmd>>31&1 != 0 {
		return 0, m.CopyOut(arg, b)
	}
	return 0, nil
}

// queue finds the queue for a buffer type.
func (v *vidM2M) queue(typ uint32) (*vidQueue, error) {
	switch typ {
	case typeCapture:
		return &v.cap, nil
	case typeOutput:
		return &v.out, nil
	}
	return nil, EINVAL
}

func (f *vidFile) ioctl(nr uint64, b []byte) error {
	v, le := f.v, binary.LittleEndian
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return ENODEV
	}
	typ := le.Uint32(b)
	switch nr {
	case 0: // QUERYCAP
		const caps = 0x4000 | 0x200000 | 0x4000000 // M2M_MPLANE, EXT_PIX_FORMAT, STREAMING
		card := "bacon decoder"
		if v.enc {
			card = "bacon encoder"
		}
		copy(b[0:15], "bacon")
		copy(b[16:47], card)
		copy(b[48:79], "platform:bacon")
		le.PutUint32(b[80:], 6<<16|1<<8)
		le.PutUint32(b[84:], caps|0x80000000) // DEVICE_CAPS
		le.PutUint32(b[88:], caps)
		return nil

	case 2: // ENUM_FMT
		q, err := v.queue(le.Uint32(b[4:]))
		if err != nil {
			return err
		}
		list := v.formats(q.capture)
		i := le.Uint32(b)
		if i >= uint32(len(list)) {
			return EINVAL
		}
		clear(b[8:])
		name := map[uint32]string{fourNV12: "Y/CbCr 4:2:0", fourYU12: "Planar YUV 4:2:0"}[list[i]]
		if name == "" {
			le.PutUint32(b[8:], 1) // COMPRESSED
			if !v.enc {
				le.PutUint32(b[8:], 1|8) // DYN_RESOLUTION
			}
			name = "H.264"
			if list[i] == video.FourCC(hwmediacodec.HEVC) {
				name = "HEVC"
			}
		}
		copy(b[12:43], name)
		le.PutUint32(b[44:], list[i])
		return nil

	case 4, 5, 64: // G_FMT, S_FMT, TRY_FMT
		q, err := v.queue(typ)
		if err != nil {
			return err
		}
		if nr == 4 {
			q.fmt.put(b)
			return nil
		}
		return v.setFormat(q, b, nr == 5)

	case 8: // REQBUFS
		q, err := v.queue(le.Uint32(b[4:]))
		if err != nil {
			return err
		}
		if le.Uint32(b[8:]) != memoryMmap {
			return EINVAL
		}
		if len(v.formats(q.capture)) == 0 {
			return EINVAL
		}
		n, err := v.allocate(q, int(min(le.Uint32(b), 32)))
		le.PutUint32(b, uint32(n))
		clear(b[12:])
		le.PutUint32(b[12:], 1) // SUPPORTS_MMAP
		return err

	case 18, 19: // STREAMON, STREAMOFF
		q, err := v.queue(typ)
		if err != nil {
			return err
		}
		if nr == 18 {
			return v.streamOn(q)
		}
		v.streamOff(q)
		return nil

	case 21, 22: // G_PARM, S_PARM
		if !v.enc {
			return ENOTTY
		}
		if typ != typeOutput {
			return EINVAL
		}
		num, den := le.Uint32(b[12:]), le.Uint32(b[16:])
		if nr == 22 && num > 0 && den > 0 && den/num < 1000 {
			v.encoding.fps = [2]uint32{den, num}
		}
		clear(b[4:])
		le.PutUint32(b[4:], 0x1000) // TIMEPERFRAME
		le.PutUint32(b[12:], v.encoding.fps[1])
		le.PutUint32(b[16:], v.encoding.fps[0])
		return nil

	case 27: // G_CTRL
		x, err := v.getControl(typ)
		le.PutUint32(b[4:], uint32(x))
		return err
	case 28: // S_CTRL
		x, err := v.setControl(typ, int32(le.Uint32(b[4:])), true)
		le.PutUint32(b[4:], uint32(x))
		return err

	case 36, 103: // QUERYCTRL, QUERY_EXT_CTRL
		c := v.findControl(typ)
		if c == nil {
			return EINVAL
		}
		clear(b)
		le.PutUint32(b, c.id)
		le.PutUint32(b[4:], c.typ)
		copy(b[8:39], c.name)
		if nr == 36 {
			for i, x := range []int32{c.min, c.max, c.step(), c.def, int32(c.flags)} {
				le.PutUint32(b[40+4*i:], uint32(x))
			}
			return nil
		}
		for i, x := range []int32{c.min, c.max, c.step(), c.def} {
			le.PutUint64(b[40+8*i:], uint64(int64(x)))
		}
		le.PutUint32(b[72:], c.flags)
		le.PutUint32(b[76:], 4) // element size
		le.PutUint32(b[80:], 1) // elements
		return nil
	case 37: // QUERYMENU
		c := v.findControl(typ)
		i := le.Uint32(b[4:])
		if c == nil || c.typ != ctrlMenu || i > uint32(c.max) || c.menu[i] == "" {
			return EINVAL
		}
		clear(b[8:])
		copy(b[8:39], c.menu[i])
		return nil

	case 58: // CROPCAP
		q, err := v.anyQueue(typ)
		if err != nil {
			return err
		}
		clear(b[4:])
		for _, o := range []int{4, 20} {
			le.PutUint32(b[o+8:], uint32(q.w))
			le.PutUint32(b[o+12:], uint32(q.h))
		}
		le.PutUint32(b[36:], 1)
		le.PutUint32(b[40:], 1)
		return nil

	case 74: // ENUM_FRAMESIZES
		fourcc := le.Uint32(b[4:])
		if le.Uint32(b) != 0 || !v.supports(fourcc) {
			return EINVAL
		}
		clear(b[8:])
		for i, x := range []uint32{3, 16, 8192, 2, 16, 8192, 2} { // stepwise
			le.PutUint32(b[8+4*i:], x)
		}
		return nil

	case 77, 78, 96, 97: // ENCODER_CMD, TRY_, DECODER_CMD, TRY_
		if v.enc != (nr < 90) {
			return ENOTTY
		}
		const start, stop = 0, 1
		if typ != start && typ != stop {
			return EINVAL
		}
		clear(b[4:])
		switch {
		case nr == 78 || nr == 97:
		case typ == stop:
			v.stop()
		case v.draining:
			return EBUSY
		default:
			v.resume()
		}
		return nil

	case 90, 91: // SUBSCRIBE_EVENT, UNSUBSCRIBE_EVENT
		if nr == 91 {
			if typ == 0 {
				clear(v.subs)
			}
			delete(v.subs, typ)
			return nil
		}
		if typ != eventEOS && (typ != eventSourceChange || v.enc) {
			return EINVAL
		}
		v.subs[typ] = true
		return nil

	case 94, 95: // G_SELECTION, S_SELECTION
		return v.selection(b, nr == 95)
	}
	return ENOTTY
}

// anyQueue is queue for the ioctls that also take single-planar types.
func (v *vidM2M) anyQueue(typ uint32) (*vidQueue, error) {
	if typ == 1 || typ == 2 {
		typ += typeCapture - 1
	}
	return v.queue(typ)
}

func (v *vidM2M) supports(fourcc uint32) bool {
	for _, capture := range []bool{false, true} {
		for _, x := range v.formats(capture) {
			if x == fourcc {
				return true
			}
		}
	}
	return false
}

// put stores the format in a struct v4l2_format.
func (f *vidFormat) put(b []byte) {
	le := binary.LittleEndian
	clear(b[8:])
	p := b[8:] // struct v4l2_pix_format_mplane
	le.PutUint32(p, uint32(f.w))
	le.PutUint32(p[4:], uint32(f.h))
	le.PutUint32(p[8:], f.fourcc)
	le.PutUint32(p[12:], 1) // FIELD_NONE
	le.PutUint32(p[16:], f.color[0])
	le.PutUint32(p[20:], f.size)
	if f.raw() {
		le.PutUint32(p[24:], uint32(f.w)) // bytes per line
	}
	p[180] = 1 // planes
	for i, c := range f.color[1:] {
		p[181+i] = byte(c)
	}
}

// setFormat is S_FMT, or TRY_FMT without set.
func (v *vidM2M) setFormat(q *vidQueue, b []byte, set bool) error {
	list := v.formats(q.capture)
	if len(list) == 0 {
		return EINVAL
	}
	le := binary.LittleEndian
	p := b[8:]
	f := vidFormat{
		fourcc: list[0],
		w:      int(min(le.Uint32(p), 8192)),
		h:      int(min(le.Uint32(p[4:]), 8192)),
		size:   le.Uint32(p[20:]),
		color:  [5]uint32{le.Uint32(p[16:]), uint32(p[181]), uint32(p[182]), uint32(p[183]), uint32(p[184])},
	}
	for _, x := range list {
		if x == le.Uint32(p[8:]) {
			f.fourcc = x
		}
	}
	if q.capture {
		f.color = v.out.fmt.color // the codec does not convert
		switch {
		case v.enc:
			f.w, f.h = v.out.fmt.w, v.out.fmt.h
		case v.source != [2]int{}:
			f.w, f.h = v.source[0], v.source[1] // the stream decides
		}
	}
	f.fix()
	if set {
		if len(q.bufs) > 0 {
			return EBUSY
		}
		q.fmt = f
		if v.source == [2]int{} || !q.capture {
			q.w, q.h = f.w, f.h
		}
		if !q.capture {
			v.source = [2]int{}
			if len(v.cap.bufs) == 0 {
				v.cap.fmt.color = f.color
				v.cap.setSize(f.w, f.h)
			}
		}
	}
	f.put(b)
	return nil
}

// selection reports the visible part of the raw pictures, and sets it for
// the encoder.
func (v *vidM2M) selection(b []byte, set bool) error {
	le := binary.LittleEndian
	q, err := v.anyQueue(le.Uint32(b))
	if err != nil {
		return err
	}
	if q.capture == v.enc {
		return EINVAL // the coded side
	}
	target := le.Uint32(b[4:])
	if target > 2 && (v.enc || target < 0x100 || target > 0x103) {
		return EINVAL
	}
	if set && v.enc && target == 0 && !q.on { // CROP
		w, h := int(le.Uint32(b[20:]))&^1, int(le.Uint32(b[24:]))&^1
		if w >= 16 && h >= 16 {
			q.w, q.h = min(w, q.fmt.w), min(h, q.fmt.h)
		}
	}
	w, h := q.w, q.h
	if v.enc && target != 0 && target != 0x100 { // defaults and bounds
		w, h = q.fmt.w, q.fmt.h
	}
	le.PutUint32(b[12:], 0)
	le.PutUint32(b[16:], 0)
	le.PutUint32(b[20:], uint32(w))
	le.PutUint32(b[24:], uint32(h))
	clear(b[28:])
	return nil
}

// ---- buffers ----

// buffer handles QUERYBUF, QBUF and DQBUF on a struct v4l2_buffer.
func (f *vidFile) buffer(t *Thread, file *File, nr uint64, b []byte) error {
	v, le := f.v, binary.LittleEndian
	planes := le.Uint64(b[64:])
	if le.Uint32(b[72:]) == 0 {
		return EINVAL
	}
	plane := make([]byte, 64)
	if err := t.P.MM.CopyIn(planes, plane); err != nil {
		return EFAULT
	}
	var ch chan struct{}
	if nr == 17 && !file.NonBlock() {
		ch = make(chan struct{}, 1)
		f.q.Subscribe(ch)
		defer f.q.Unsubscribe(ch)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	q, err := v.queue(le.Uint32(b[4:]))
	if err != nil {
		return err
	}
	if nr != 9 && le.Uint32(b[60:]) != memoryMmap {
		return EINVAL
	}
	var buf *vidBuf
	if nr == 17 {
		for {
			if buf, err = v.dequeue(q); err != EAGAIN || ch == nil {
				break
			}
			v.mu.Unlock()
			werr := t.Block(ch, -1)
			v.mu.Lock()
			if werr == EINTR {
				return ERESTARTSYS
			}
		}
		if err != nil {
			return err
		}
	} else {
		i := le.Uint32(b)
		if i >= uint32(len(q.bufs)) {
			return EINVAL
		}
		buf = q.bufs[i]
	}
	if nr == 15 {
		if buf.state != bufIdle {
			return EINVAL
		}
		if v.broken {
			return EIO
		}
		if le.Uint32(b[12:])&0x800000 != 0 {
			return EINVAL // no media requests
		}
		if !q.capture {
			buf.used = min(le.Uint32(plane), buf.size)
			if v.enc && buf.used == 0 {
				buf.used = buf.size
			}
			copy(buf.time[:], b[24:40])
			buf.forceKey = v.forceKey
			v.forceKey = false
		}
		buf.flags = 0
		v.enqueue(q, buf)
	}
	// Describe the buffer.
	flags := buf.flags | bufMapped | bufCopyTime
	switch buf.state {
	case bufInUse:
		flags |= bufQueued
	case bufFilled:
		flags |= bufDone
	}
	le.PutUint32(b, uint32(buf.index))
	le.PutUint32(b[8:], 0)
	le.PutUint32(b[12:], flags)
	le.PutUint32(b[16:], 1) // FIELD_NONE
	copy(b[24:40], buf.time[:])
	le.PutUint32(b[56:], buf.seq)
	le.PutUint32(b[60:], memoryMmap)
	le.PutUint32(b[72:], 1) // planes
	clear(plane)
	le.PutUint32(plane, buf.used)
	le.PutUint32(plane[4:], buf.size)
	le.PutUint32(plane[8:], uint32(buf.off))
	return t.P.MM.CopyOut(planes, plane)
}

// ---- events ----

func (f *vidFile) event(t *Thread, file *File, b []byte) error {
	v, le := f.v, binary.LittleEndian
	ch := make(chan struct{}, 1)
	f.q.Subscribe(ch)
	defer f.q.Unsubscribe(ch)
	v.mu.Lock()
	defer v.mu.Unlock()
	for len(v.events) == 0 {
		if file.NonBlock() {
			return ENOENT
		}
		v.mu.Unlock()
		err := t.Block(ch, -1)
		v.mu.Lock()
		if err == EINTR {
			return ERESTARTSYS
		}
	}
	typ := v.events[0]
	v.events = v.events[1:]
	clear(b)
	le.PutUint32(b, typ)
	if typ == eventSourceChange {
		le.PutUint32(b[8:], 1) // RESOLUTION
	}
	le.PutUint32(b[72:], uint32(len(v.events)))
	le.PutUint32(b[76:], v.evSeq)
	v.evSeq++
	putTimespec(b[80:], monotonicNow())
	return nil
}

// ---- controls ----

const (
	ctrlInteger = 1
	ctrlBoolean = 2
	ctrlMenu    = 3
	ctrlButton  = 4
	ctrlClass   = 6 // a heading

	ctrlReadOnly  = 0x4
	ctrlWriteOnly = 0x40
	ctrlNext      = 0x80000000 // query the control after this one

	codecBase      = 0x990900
	cidMinCapture  = 0x980927
	cidMinOutput   = 0x980928
	cidBFrames     = codecBase + 202
	cidGOP         = codecBase + 203
	cidBitrateMode = codecBase + 206
	cidBitrate     = codecBase + 207
	cidFrameRC     = codecBase + 215
	cidHeaderMode  = codecBase + 216
	cidRepeatSeq   = codecBase + 226
	cidForceKey    = codecBase + 229
	cidH264Level   = codecBase + 359
	cidH264Profile = codecBase + 363
	cidHEVCProfile = codecBase + 615
	cidHEVCLevel   = codecBase + 616
)

type vidControl struct {
	id            uint32
	typ           uint32
	name          string
	min, max, def int32
	flags         uint32
	menu          map[uint32]string
}

func (c *vidControl) step() int32 {
	if c.typ == ctrlClass || c.typ == ctrlButton {
		return 0
	}
	return 1
}

func menu(items ...string) map[uint32]string {
	m := map[uint32]string{}
	for i, s := range items {
		m[uint32(i)] = s
	}
	return m
}

var (
	userClass  = vidControl{0x980001, ctrlClass, "User Controls", 0, 0, 0, ctrlReadOnly | ctrlWriteOnly, nil}
	codecClass = vidControl{0x990001, ctrlClass, "Codec Controls", 0, 0, 0, ctrlReadOnly | ctrlWriteOnly, nil}
)

var decoderControls = []vidControl{
	userClass,
	{cidMinCapture, ctrlInteger, "Min Number of Capture Buffers", 2, 2, 2, ctrlReadOnly, nil},
}

// encoderControls is sorted by id. The encoder chooses the level itself and
// always puts parameter sets before key frames; the controls for these exist
// because applications insist on them.
var encoderControls = []vidControl{
	userClass,
	{cidMinOutput, ctrlInteger, "Min Number of Output Buffers", 1, 1, 1, ctrlReadOnly, nil},
	codecClass,
	{cidBFrames, ctrlInteger, "Video B Frames", 0, 0, 0, 0, nil},
	{cidGOP, ctrlInteger, "Video GOP Size", 0, 65535, 60, 0, nil},
	{cidBitrateMode, ctrlMenu, "Video Bitrate Mode", 0, 1, 0, 0, menu("Variable Bitrate", "Constant Bitrate")},
	{cidBitrate, ctrlInteger, "Video Bitrate", 0, 1 << 30, 0, 0, nil},
	{cidFrameRC, ctrlBoolean, "Frame Level Rate Control Enable", 1, 1, 1, 0, nil},
	{cidHeaderMode, ctrlMenu, "Sequence Header Mode", 0, 1, 1, 0, map[uint32]string{1: "Joined With 1st Frame"}},
	{cidRepeatSeq, ctrlBoolean, "Repeat Sequence Header", 1, 1, 1, 0, nil},
	{cidForceKey, ctrlButton, "Force Key Frame", 0, 0, 0, ctrlWriteOnly, nil},
	{cidH264Level, ctrlMenu, "H264 Level", 0, 15, 11, 0, menu("1", "1b", "1.1", "1.2", "1.3", "2", "2.1", "2.2",
		"3", "3.1", "3.2", "4", "4.1", "4.2", "5", "5.1")},
	{cidH264Profile, ctrlMenu, "H264 Profile", 0, 4, 4, 0, map[uint32]string{0: "Baseline", 1: "Constrained Baseline", 2: "Main", 4: "High"}},
	{cidHEVCProfile, ctrlMenu, "HEVC Profile", 0, 0, 0, 0, menu("Main")},
	{cidHEVCLevel, ctrlMenu, "HEVC Level", 0, 12, 6, 0, menu("1", "2", "2.1", "3", "3.1", "4", "4.1", "5", "5.1",
		"5.2", "6", "6.1", "6.2")},
}

func (v *vidM2M) findControl(id uint32) *vidControl {
	list := decoderControls
	if v.enc {
		list = encoderControls
	}
	for i := range list {
		c := &list[i]
		if id&ctrlNext != 0 && c.id > id&0x0fffffff || c.id == id {
			return c
		}
	}
	return nil
}

func (v *vidM2M) getControl(id uint32) (int32, error) {
	c := v.findControl(id)
	if c == nil || id&ctrlNext != 0 {
		return 0, EINVAL
	}
	if c.flags&ctrlWriteOnly != 0 {
		return 0, EACCES
	}
	if x, ok := v.controls[id]; ok {
		return x, nil
	}
	return c.def, nil
}

// setControl checks a control's value and, with set, stores it. The encoder
// is opened with the values at the time of the first picture. It returns the
// value that counts.
func (v *vidM2M) setControl(id uint32, x int32, set bool) (int32, error) {
	c := v.findControl(id)
	if c == nil || id&ctrlNext != 0 {
		return x, EINVAL
	}
	if c.flags&ctrlReadOnly != 0 {
		return x, EACCES
	}
	if c.typ == ctrlInteger {
		x = min(max(x, c.min), c.max)
	} else if c.typ != ctrlButton && (x < c.min || x > c.max) {
		return x, ERANGE
	} else if c.typ == ctrlMenu && c.menu[uint32(x)] == "" {
		return x, EINVAL
	}
	if !set {
		return x, nil
	}
	e := &v.encoding
	switch id {
	case cidForceKey:
		v.forceKey = true
		return x, nil
	case cidGOP:
		e.gop = int(x)
	case cidBitrate:
		e.bitrate = int(x)
	case cidBitrateMode:
		e.cbr = x == 1
	case cidH264Profile:
		e.profile = map[int32]hwmediacodec.Profile{
			0: hwmediacodec.ProfileBaseline, 1: hwmediacodec.ProfileBaseline,
			2: hwmediacodec.ProfileMain, 4: hwmediacodec.ProfileHigh,
		}[x]
	}
	if v.controls == nil {
		v.controls = map[uint32]int32{}
	}
	v.controls[id] = x
	return x, nil
}

// extControls handles the ioctls on a struct v4l2_ext_controls.
func (f *vidFile) extControls(t *Thread, nr uint64, b []byte) error {
	v, le := f.v, binary.LittleEndian
	n := le.Uint32(b[4:])
	at := le.Uint64(b[24:])
	if n > 1024 {
		return EINVAL
	}
	list := make([]byte, 20*n)
	if err := t.P.MM.CopyIn(at, list); err != nil {
		return EFAULT
	}
	const defaults = 0x0f000000
	class := le.Uint32(b)
	if class != 0 && class != 0x980000 && (class != 0x990000 || !v.enc) && (class != defaults || nr != 71) {
		return EINVAL
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	// All are checked before any is set.
	for _, set := range []bool{false, true} {
		if set && nr != 72 {
			break
		}
		for i := uint32(0); i < n; i++ {
			c := list[20*i:]
			id := le.Uint32(c)
			x, err := int32(le.Uint32(c[12:])), error(nil)
			if class != 0 && class != defaults && id&0x0fff0000 != class {
				err = EINVAL
			} else if nr != 71 {
				x, err = v.setControl(id, x, set)
			} else if x, err = v.getControl(id); class == defaults && err == nil {
				x = v.findControl(id).def
			}
			if err != nil {
				le.PutUint32(b[8:], n) // nothing was done
				if nr == 73 {
					le.PutUint32(b[8:], i)
				}
				return err
			}
			le.PutUint64(c[12:], uint64(uint32(x)))
		}
	}
	return t.P.MM.CopyOut(at, list)
}
