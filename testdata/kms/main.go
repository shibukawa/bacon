// Command kms checks /dev/dri/card0 and /dev/input with raw ioctls, as
// modetest and drm_hwcomposer use them: it finds the connector and its mode,
// draws into two dumb buffers, sets the mode with the first (red), flips to
// the second (green) with an event, repaints the first blue and shows it
// with an atomic commit (event and out fence), waits for a vblank, then
// reads a touch and a key that the test sends. It prints "ok" when all is
// well.
package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

var le = binary.LittleEndian

func ioc(dir, typ, nr, size uintptr) uintptr { return dir<<30 | size<<16 | typ<<8 | nr }

const (
	iocW  = 1
	iocR  = 2
	iocRW = 3
)

func drm(nr, size uintptr) uintptr { return ioc(iocRW, 'd', nr, size) }

var fd int

func ioctl(req uintptr, b []byte) error {
	var p unsafe.Pointer
	if len(b) > 0 {
		p = unsafe.Pointer(&b[0])
	}
	_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(p))
	if e != 0 {
		return e
	}
	return nil
}

func must(what string, err error) {
	if err != nil {
		fmt.Printf("%s: %v\n", what, err)
		os.Exit(1)
	}
}

func check(ok bool, f string, args ...any) {
	if !ok {
		fmt.Printf(f+"\n", args...)
		os.Exit(1)
	}
}

func ptr[T any](p *T) uint64 { return uint64(uintptr(unsafe.Pointer(p))) }

func slicePtr[T any](s []T) uint64 { return uint64(uintptr(unsafe.Pointer(&s[0]))) }

type dumb struct {
	handle, pitch uint32
	size          uint64
	mem           []byte
	fb            uint32
}

func newDumb(w, h uint32) *dumb { return newDumbFormat(w, h, 0x34325258) } // XRGB8888

func newDumbFormat(w, h, format uint32) *dumb {
	b := make([]byte, 32)
	le.PutUint32(b[0:], h)
	le.PutUint32(b[4:], w)
	le.PutUint32(b[8:], 32)
	must("CREATE_DUMB", ioctl(drm(0xb2, 32), b))
	d := &dumb{handle: le.Uint32(b[16:]), pitch: le.Uint32(b[20:]), size: le.Uint64(b[24:])}
	check(d.pitch >= 4*w && d.size >= uint64(d.pitch)*uint64(h), "dumb: pitch %d size %d", d.pitch, d.size)
	m := make([]byte, 16)
	le.PutUint32(m, d.handle)
	must("MAP_DUMB", ioctl(drm(0xb3, 16), m))
	mem, err := unix.Mmap(fd, int64(le.Uint64(m[8:])), int(d.size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	must("mmap", err)
	d.mem = mem
	f := make([]byte, 104)
	le.PutUint32(f[4:], w)
	le.PutUint32(f[8:], h)
	le.PutUint32(f[12:], format)
	le.PutUint32(f[20:], d.handle)
	le.PutUint32(f[36:], d.pitch)
	must("ADDFB2", ioctl(drm(0xb8, 104), f))
	d.fb = le.Uint32(f)
	return d
}

func (d *dumb) fill(w, h, color uint32) {
	for y := uint32(0); y < h; y++ {
		for x := uint32(0); x < w; x++ {
			le.PutUint32(d.mem[y*d.pitch+4*x:], color)
		}
	}
}

// readEvent waits for one DRM event and returns its type and user data.
func readEvent() (uint32, uint64, uint32) {
	pfd := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	n, err := unix.Poll(pfd, 5000)
	must("poll", err)
	check(n == 1, "no event")
	b := make([]byte, 64)
	n, err = unix.Read(fd, b)
	must("read event", err)
	check(n == 32 && le.Uint32(b[4:]) == 32, "event of %d bytes", n)
	check(le.Uint32(b[28:]) != 0, "event without its CRTC")
	return le.Uint32(b), le.Uint64(b[8:]), le.Uint32(b[24:])
}

// propID finds the ID of a property of an object by name.
func propID(obj, typ uint32, name string) uint32 {
	b := make([]byte, 32)
	le.PutUint32(b[20:], obj)
	le.PutUint32(b[24:], typ)
	must("OBJ_GETPROPERTIES", ioctl(drm(0xb9, 32), b))
	n := le.Uint32(b[16:])
	ids := make([]uint32, n)
	vals := make([]uint64, n)
	le.PutUint64(b[0:], slicePtr(ids))
	le.PutUint64(b[8:], slicePtr(vals))
	must("OBJ_GETPROPERTIES", ioctl(drm(0xb9, 32), b))
	for _, id := range ids {
		p := make([]byte, 64)
		le.PutUint32(p[16:], id)
		must("GETPROPERTY", ioctl(drm(0xaa, 64), p))
		if string(bytes.TrimRight(p[24:56], "\x00")) == name {
			return id
		}
	}
	fmt.Printf("no property %s of %d\n", name, obj)
	os.Exit(1)
	return 0
}

func main() {
	var err error
	fd, err = unix.Open("/dev/dri/card0", unix.O_RDWR|unix.O_CLOEXEC, 0)
	must("open card0", err)

	name := make([]byte, 32)
	v := make([]byte, 64)
	le.PutUint64(v[16:], uint64(len(name)))
	le.PutUint64(v[24:], slicePtr(name))
	must("VERSION", ioctl(drm(0x00, 64), v))
	check(string(name[:le.Uint64(v[16:])]) == "bacon", "driver %q", name)

	c := make([]byte, 16)
	le.PutUint64(c, 1) // DRM_CAP_DUMB_BUFFER
	must("GET_CAP", ioctl(drm(0x0c, 16), c))
	check(le.Uint64(c[8:]) == 1, "no dumb buffers")

	// Resources: counts first, then the IDs.
	res := make([]byte, 64)
	must("GETRESOURCES", ioctl(drm(0xa0, 64), res))
	check(le.Uint32(res[36:]) == 1 && le.Uint32(res[40:]) == 1 && le.Uint32(res[44:]) == 1, "resources %v", res[32:48])
	var crtc, conn, enc uint32
	le.PutUint64(res[8:], ptr(&crtc))
	le.PutUint64(res[16:], ptr(&conn))
	le.PutUint64(res[24:], ptr(&enc))
	must("GETRESOURCES", ioctl(drm(0xa0, 64), res))

	// The connector and its mode.
	cb := make([]byte, 80)
	le.PutUint32(cb[48:], conn)
	must("GETCONNECTOR", ioctl(drm(0xa7, 80), cb))
	check(le.Uint32(cb[60:]) == 1 && le.Uint32(cb[32:]) == 1, "connector: connection %d, %d modes", le.Uint32(cb[60:]), le.Uint32(cb[32:]))
	mode := make([]byte, 68)
	le.PutUint64(cb[8:], slicePtr(mode))
	le.PutUint32(cb[36:], 0)
	le.PutUint32(cb[40:], 0)
	must("GETCONNECTOR", ioctl(drm(0xa7, 80), cb))
	w, h := uint32(le.Uint16(mode[4:])), uint32(le.Uint16(mode[14:]))
	check(w > 0 && h > 0 && le.Uint32(mode[24:]) == 60, "mode %dx%d@%d", w, h, le.Uint32(mode[24:]))

	// Input devices, before anything is shown: the test sends its input
	// once the last frame is on the screen.
	touch, err := unix.Open("/dev/input/event0", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	must("open event0", err)
	kbd, err := unix.Open("/dev/input/event1", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	must("open event1", err)
	evName := make([]byte, 64)
	_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(touch), ioc(iocR, 'E', 0x06, 64), uintptr(unsafe.Pointer(&evName[0])))
	check(e == 0 && string(bytes.TrimRight(evName, "\x00")) == "bacon touchscreen", "EVIOCGNAME %q %v", evName, e)
	abs := make([]byte, 24)
	_, _, e = unix.Syscall(unix.SYS_IOCTL, uintptr(touch), ioc(iocR, 'E', 0x40+0x35, 24), uintptr(unsafe.Pointer(&abs[0])))
	check(e == 0 && le.Uint32(abs[8:]) == w-1, "EVIOCGABS(ABS_MT_POSITION_X) %v: max %d", e, le.Uint32(abs[8:]))
	clock := int32(unix.CLOCK_MONOTONIC)
	_, _, e = unix.Syscall(unix.SYS_IOCTL, uintptr(touch), ioc(iocW, 'E', 0xa0, 4), uintptr(unsafe.Pointer(&clock)))
	check(e == 0, "EVIOCSCLOCKID: %v", e)

	a, b := newDumb(w, h), newDumb(w, h)
	a.fill(w, h, 0xff0000)
	b.fill(w, h, 0x00ff00)

	// Legacy: the mode with a, then a flip to b.
	sc := make([]byte, 104)
	le.PutUint64(sc[0:], ptr(&conn))
	le.PutUint32(sc[8:], 1)
	le.PutUint32(sc[12:], crtc)
	le.PutUint32(sc[16:], a.fb)
	le.PutUint32(sc[32:], 1)
	copy(sc[36:], mode)
	must("SETCRTC", ioctl(drm(0xa2, 104), sc))
	gc := make([]byte, 104)
	le.PutUint32(gc[12:], crtc)
	must("GETCRTC", ioctl(drm(0xa1, 104), gc))
	check(le.Uint32(gc[16:]) == a.fb && le.Uint32(gc[32:]) == 1, "GETCRTC: fb %d, mode_valid %d", le.Uint32(gc[16:]), le.Uint32(gc[32:]))

	pf := make([]byte, 24)
	le.PutUint32(pf[0:], crtc)
	le.PutUint32(pf[4:], b.fb)
	le.PutUint32(pf[8:], 1) // DRM_MODE_PAGE_FLIP_EVENT
	le.PutUint64(pf[16:], 0x1234)
	must("PAGE_FLIP", ioctl(drm(0xb0, 24), pf))
	typ, data, seq1 := readEvent()
	check(typ == 2 && data == 0x1234, "flip event %d %#x", typ, data)

	// Atomic: a, now blue, with an event and an out fence.
	c = make([]byte, 16)
	le.PutUint64(c, 3) // DRM_CLIENT_CAP_ATOMIC
	le.PutUint64(c[8:], 1)
	must("SET_CLIENT_CAP", ioctl(drm(0x0d, 16), c))
	pr := make([]byte, 16)
	var plane uint32
	le.PutUint64(pr, ptr(&plane))
	le.PutUint32(pr[8:], 1)
	must("GETPLANERESOURCES", ioctl(drm(0xb5, 16), pr))
	check(le.Uint32(pr[8:]) == 1 && plane != 0, "planes: %d", le.Uint32(pr[8:]))
	fbProp := propID(plane, 0xeeeeeeee, "FB_ID")
	fenceProp := propID(crtc, 0xcccccccc, "OUT_FENCE_PTR")
	a.fill(w, h, 0x0000ff)
	fence := int32(-1)
	objs := []uint32{plane, crtc}
	counts := []uint32{1, 1}
	props := []uint32{fbProp, fenceProp}
	vals := []uint64{uint64(a.fb), ptr(&fence)}
	at := make([]byte, 56)
	le.PutUint32(at[0:], 0x1|0x200) // PAGE_FLIP_EVENT | NONBLOCK
	le.PutUint32(at[4:], 2)
	le.PutUint64(at[8:], slicePtr(objs))
	le.PutUint64(at[16:], slicePtr(counts))
	le.PutUint64(at[24:], slicePtr(props))
	le.PutUint64(at[32:], slicePtr(vals))
	le.PutUint64(at[48:], 0x5678)
	must("ATOMIC", ioctl(drm(0xbc, 56), at))
	check(fence >= 0, "no out fence")
	pfd := []unix.PollFd{{Fd: fence, Events: unix.POLLIN}}
	n, err := unix.Poll(pfd, 5000)
	check(err == nil && n == 1, "fence: %d %v", n, err)
	typ, data, seq2 := readEvent()
	check(typ == 2 && data == 0x5678 && seq2 > seq1, "atomic event %d %#x seq %d after %d", typ, data, seq2, seq1)
	unix.Close(int(fence))

	// A plane that is not full screen is refused; TEST_ONLY changes nothing.
	wProp := propID(plane, 0xeeeeeeee, "CRTC_W")
	le.PutUint32(at[0:], 0x100) // TEST_ONLY
	le.PutUint32(at[4:], 1)
	counts = []uint32{1}
	props = []uint32{wProp}
	vals = []uint64{uint64(w / 2)}
	objs = []uint32{plane}
	le.PutUint64(at[8:], slicePtr(objs))
	le.PutUint64(at[16:], slicePtr(counts))
	le.PutUint64(at[24:], slicePtr(props))
	le.PutUint64(at[32:], slicePtr(vals))
	check(ioctl(drm(0xbc, 56), at) == unix.EINVAL, "half-wide plane accepted")

	// A vblank: the sequence goes on.
	vb := make([]byte, 24)
	le.PutUint32(vb[0:], 1) // RELATIVE
	le.PutUint32(vb[4:], 1)
	must("WAIT_VBLANK", ioctl(drm(0x3a, 24), vb))
	check(le.Uint32(vb[4:]) > seq2, "vblank %d after %d", le.Uint32(vb[4:]), seq2)

	// The touch and the key that the test sends.
	want := [][3]int32{{3, 0x39, -2}, {3, 0x35, 10}, {3, 0x36, 20}, {1, 0x14a, 1}}
	ev := readInput(touch, len(want)+3)
	for _, x := range want {
		found := false
		for _, e := range ev {
			if e[0] == x[0] && e[1] == x[1] && (x[2] == -2 && e[2] >= 0 || e[2] == x[2]) {
				found = true
			}
		}
		check(found, "touch: no %v in %v", x, ev)
	}
	ev = readInput(kbd, 2)
	check(ev[0] == [3]int32{1, 30, 1} && ev[1] == [3]int32{0, 0, 0}, "key: %v", ev)
	fmt.Println("ok")
}

// readInput reads input events until a SYN_REPORT, at most max.
func readInput(fd, max int) [][3]int32 {
	var evs [][3]int32
	b := make([]byte, 24)
	for len(evs) < max {
		n, err := unix.Read(fd, b)
		must("read input", err)
		check(n == 24, "input event of %d bytes", n)
		e := [3]int32{int32(le.Uint16(b[16:])), int32(le.Uint16(b[18:])), int32(le.Uint32(b[20:]))}
		evs = append(evs, e)
		if e[0] == 0 && e[1] == 0 {
			break
		}
	}
	return evs
}
