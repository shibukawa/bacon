//go:build amd64 || arm64

// Package helper is the program bacon-gpu: it loads virglrenderer and does
// what the process of a container asks for over a socket (package wire). Most
// of what it is asked comes from the guest. virglrenderer runs the Vulkan
// commands in a process of its own, virgl_render_server, which it starts and
// which is confined as the helper is.
package helper

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"

	"golang.org/x/sys/unix"

	"github.com/shibukawa/bacon/internal/virgl/wire"
)

// Main serves the socket fd until its other end closes.
func Main(fd int) error {
	if t, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE); err != nil || t != unix.SOCK_STREAM {
		return errors.New("bacon starts this program for containers with --gpus")
	}
	unix.CloseOnExec(fd)
	go endWith(fd)
	runtime.LockOSThread()
	c := wire.New(fd, wire.MaxRequest)
	r, devices, err := setup(c)
	m := &wire.Msg{Op: wire.OpInit, FD: wire.NoFD, Data: []byte(devices)}
	if err != nil {
		m.Err, m.Data = -1, []byte(err.Error())
	}
	if serr := c.Send(m); serr != nil || err != nil {
		return serr // err was told
	}
	for {
		m, err := c.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		a := r.do(m)
		if m.FD != wire.NoFD { // not taken
			unix.Close(m.FD)
		}
		if m.Seq == 0 {
			continue
		}
		a.Op, a.Seq = m.Op, m.Seq
		err = c.Send(a)
		if a.FD != wire.NoFD {
			unix.Close(a.FD)
		}
		if err != nil {
			return err
		}
	}
}

// endWith ends the helper, and what it started, when the container's process
// has closed the socket or is gone, even if a driver hangs.
func endWith(fd int) {
	p := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLRDHUP}}
	for {
		if n, err := unix.Poll(p, -1); n > 0 || err != nil && err != unix.EINTR {
			break
		}
	}
	if unix.Getpgrp() == os.Getpid() {
		unix.Kill(0, unix.SIGKILL) // the group, with this process
	}
	os.Exit(0)
}

func setup(c *wire.Conn) (*renderer, string, error) {
	lib, err := findLibrary()
	if err != nil {
		return nil, "", err
	}
	if err := confine(lib); err != nil {
		return nil, "", err
	}
	devices, err := vulkanDevices()
	if err != nil {
		return nil, "", err
	}
	r, err := load(lib, func(ctx, ring uint32, id uint64) {
		c.Send(&wire.Msg{Op: wire.OpFenceDone, A: [6]uint64{uint64(ctx), uint64(ring), id}, FD: wire.NoFD})
	})
	return r, devices, err
}

// do does what m asks for and returns the answer.
func (r *renderer) do(m *wire.Msg) *wire.Msg {
	a := &wire.Msg{FD: wire.NoFD}
	fail := func(what string, ret int32) *wire.Msg {
		a.Err, a.Data = ret, []byte(what)
		return a
	}
	u := func(i int) uint32 { return uint32(m.A[i]) }
	switch m.Op {
	case wire.OpCapset:
		a.Data = r.capset(u(0))
	case wire.OpCreate:
		if ret := r.createContext(u(0), u(1), string(m.Data)); ret != 0 {
			return fail("virglrenderer makes no context (is virgl_render_server installed?)", ret)
		}
	case wire.OpDestroy:
		r.ctxDestroy(u(0))
	case wire.OpSubmit:
		if ret := r.submit(u(0), m.Data); ret != 0 {
			return fail("virglrenderer refuses the commands", ret)
		}
	case wire.OpFence:
		if ret := r.ctxFence(u(0), 0, u(1), m.A[2]); ret != 0 {
			return fail("virglrenderer makes no fence", ret)
		}
	case wire.OpBlob:
		if ret := r.createBlob(u(0), u(1), u(2), u(3), m.A[4], m.A[5]); ret != 0 {
			return fail("virglrenderer makes no resource", ret)
		}
		r.attach(int32(u(1)), int32(u(0)))
	case wire.OpAttach:
		r.attach(int32(u(0)), int32(u(1)))
	case wire.OpDetach:
		r.detach(int32(u(0)), int32(u(1)))
	case wire.OpExport:
		fd, off, err := r.export(u(0))
		if err != nil {
			return fail(err.Error(), -1)
		}
		a.FD, a.A[0], a.A[1] = fd, off, r.cache(u(0))
	case wire.OpUnref:
		r.unref(u(0))
	case wire.OpScanout:
		fd, pitch, err := r.scanout(u(0), u(1))
		if err != nil {
			return fail(err.Error(), -1)
		}
		a.FD, a.A[0] = fd, uint64(pitch)
	case wire.OpImport:
		if m.FD == wire.NoFD {
			return fail("no descriptor to import", -1)
		}
		if ret := r.importFD(u(0), m.FD, m.A[1]); ret != 0 {
			return fail("virglrenderer does not import the buffer", ret)
		}
		m.FD = wire.NoFD // virglrenderer's now
	default:
		return fail(fmt.Sprintf("unknown request %d", m.Op), -1)
	}
	return a
}
