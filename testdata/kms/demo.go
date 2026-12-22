package main

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// demo draws until it is killed, for looking at the screen with bacon
// android view: red, green, blue and white quadrants (top left, top right,
// bottom left, bottom right), a bar that moves, and a black square where the
// screen is touched. With rgba, the buffers are XBGR8888 (Android's RGBX),
// else XRGB8888.
func demo(rgba bool) {
	var err error
	fd, err = unix.Open("/dev/dri/card0", unix.O_RDWR|unix.O_CLOEXEC, 0)
	must("open card0", err)
	touch, err := unix.Open("/dev/input/event0", unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	must("open event0", err)
	kbd, err := unix.Open("/dev/input/event1", unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	must("open event1", err)

	res := make([]byte, 64)
	var crtc, conn, enc uint32
	must("GETRESOURCES", ioctl(drm(0xa0, 64), res))
	le.PutUint64(res[8:], ptr(&crtc))
	le.PutUint64(res[16:], ptr(&conn))
	le.PutUint64(res[24:], ptr(&enc))
	must("GETRESOURCES", ioctl(drm(0xa0, 64), res))
	cb := make([]byte, 80)
	le.PutUint32(cb[48:], conn)
	must("GETCONNECTOR", ioctl(drm(0xa7, 80), cb))
	mode := make([]byte, 68)
	le.PutUint64(cb[8:], slicePtr(mode))
	le.PutUint32(cb[36:], 0)
	le.PutUint32(cb[40:], 0)
	must("GETCONNECTOR", ioctl(drm(0xa7, 80), cb))
	w, h := uint32(le.Uint16(mode[4:])), uint32(le.Uint16(mode[14:]))
	fmt.Printf("%dx%d\n", w, h)

	format := uint32(0x34325258) // XRGB8888: B, G, R, X in memory
	rgb := func(r, g, b uint32) uint32 { return r<<16 | g<<8 | b }
	if rgba {
		format = 0x34324258 // XBGR8888: R, G, B, X
		rgb = func(r, g, b uint32) uint32 { return b<<16 | g<<8 | r }
	}
	bufs := []*dumb{newDumbFormat(w, h, format), newDumbFormat(w, h, format)}
	sc := make([]byte, 104)
	le.PutUint64(sc[0:], ptr(&conn))
	le.PutUint32(sc[8:], 1)
	le.PutUint32(sc[12:], crtc)
	le.PutUint32(sc[16:], bufs[0].fb)
	le.PutUint32(sc[32:], 1)
	copy(sc[36:], mode)
	must("SETCRTC", ioctl(drm(0xa2, 104), sc))

	tx, ty := int32(-1), int32(-1)
	down := false
	ev := make([]byte, 24*64)
	for frame := uint32(1); ; frame++ {
		for {
			n, err := unix.Read(touch, ev)
			if err != nil || n <= 0 {
				break
			}
			for i := 0; i+24 <= n; i += 24 {
				typ, code, val := le.Uint16(ev[i+16:]), le.Uint16(ev[i+18:]), int32(le.Uint32(ev[i+20:]))
				switch {
				case typ == 3 && code == 0x35:
					tx = val
				case typ == 3 && code == 0x36:
					ty = val
				case typ == 1 && code == 0x14a:
					down = val == 1
					fmt.Printf("touch %v at %d,%d\n", down, tx, ty)
				}
			}
		}
		for {
			n, err := unix.Read(kbd, ev)
			if err != nil || n <= 0 {
				break
			}
			for i := 0; i+24 <= n; i += 24 {
				if le.Uint16(ev[i+16:]) == 1 {
					fmt.Printf("key %d %d\n", le.Uint16(ev[i+18:]), int32(le.Uint32(ev[i+20:])))
				}
			}
		}
		b := bufs[frame%2]
		px := unsafe.Slice((*uint32)(unsafe.Pointer(&b.mem[0])), len(b.mem)/4)
		stride := b.pitch / 4
		bar := frame * 4 % w
		for y := uint32(0); y < h; y++ {
			row := px[y*stride : y*stride+w]
			for x := range row {
				var c uint32
				switch {
				case y < h/2 && uint32(x) < w/2:
					c = rgb(255, 0, 0)
				case y < h/2:
					c = rgb(0, 255, 0)
				case uint32(x) < w/2:
					c = rgb(0, 0, 255)
				default:
					c = rgb(255, 255, 255)
				}
				if uint32(x) >= bar && uint32(x) < bar+16 {
					c = rgb(255, 255, 0)
				}
				if down && abs(int32(x)-tx) < 40 && abs(int32(y)-ty) < 40 {
					c = 0
				}
				row[x] = c
			}
		}
		pf := make([]byte, 24)
		le.PutUint32(pf[0:], crtc)
		le.PutUint32(pf[4:], b.fb)
		le.PutUint32(pf[8:], 1)
		must("PAGE_FLIP", ioctl(drm(0xb0, 24), pf))
		readEvent()
	}
}

func abs(v int32) int32 {
	if v < 0 {
		return -v
	}
	return v
}

func init() {
	if len(os.Args) > 1 && os.Args[1] == "-demo" {
		demo(len(os.Args) > 2 && os.Args[2] == "-rgba")
		os.Exit(0)
	}
}
