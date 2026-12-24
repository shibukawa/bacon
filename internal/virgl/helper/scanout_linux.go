//go:build amd64 || arm64

package helper

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

// The screen's buffers of a container with the GPU: the guest's gralloc
// draws into them with Venus, so the host's GPU must take them. A memfd it
// may not (amdgpu imports no shared memory as host memory), so they are the
// GPU's own: linear buffers of GBM on a render node, shared as dma-bufs,
// which bacon maps into the guest and the viewer maps to show.

const (
	gbmLib       = "libgbm.so.1"
	gbmFormatR8  = 0x20203852 // 'R8  ': rows of bytes, whatever the guest puts in them
	gbmUseRender = 1 << 2
	gbmUseLinear = 1 << 4

	blobMemHost3D = 2
)

type gbm struct {
	dev     uintptr
	create  func(dev uintptr, w, h, format, flags uint32) uintptr
	fd      func(bo uintptr) int32
	stride  func(bo uintptr) uint32
	destroy func(bo uintptr)
}

// openGBM opens GBM on a render node: $BACON_GPU_RENDER_NODE, or the
// first one there is.
func openGBM() (*gbm, error) {
	h, err := purego.Dlopen(gbmLib, purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return nil, fmt.Errorf("no GBM (%w): install libgbm1", err)
	}
	g := &gbm{}
	var createDevice func(fd int32) uintptr
	for _, f := range []struct {
		fn   any
		name string
	}{{&createDevice, "gbm_create_device"}, {&g.create, "gbm_bo_create"}, {&g.fd, "gbm_bo_get_fd"},
		{&g.stride, "gbm_bo_get_stride"}, {&g.destroy, "gbm_bo_destroy"}} {
		sym, err := purego.Dlsym(h, f.name)
		if err != nil {
			return nil, err
		}
		purego.RegisterFunc(f.fn, sym)
	}
	nodes := []string{os.Getenv("BACON_GPU_RENDER_NODE")}
	if nodes[0] == "" {
		nodes, _ = filepath.Glob("/dev/dri/renderD*")
		sort.Strings(nodes)
	}
	for _, n := range nodes {
		fd, err := unix.Open(n, unix.O_RDWR|unix.O_CLOEXEC, 0)
		if err != nil {
			continue
		}
		if g.dev = createDevice(int32(fd)); g.dev != 0 {
			return g, nil // the device keeps fd
		}
		unix.Close(fd)
	}
	return nil, errors.New("GBM opens no render node")
}

// scanout makes a linear buffer of rows rows of pitch bytes and returns its
// dma-buf; the GPU's rows may be longer, which the caller is told.
func (r *renderer) scanout(pitch, rows uint32) (int, uint32, error) {
	if pitch == 0 || rows == 0 || pitch > 1<<16 || rows > 1<<16 {
		return -1, 0, errors.New("no such buffer")
	}
	if r.gbm == nil {
		g, err := openGBM()
		if err != nil {
			return -1, 0, err
		}
		r.gbm = g
	}
	g := r.gbm
	bo := g.create(g.dev, pitch, rows, gbmFormatR8, gbmUseLinear|gbmUseRender)
	if bo == 0 {
		bo = g.create(g.dev, pitch, rows, gbmFormatR8, gbmUseLinear)
	}
	if bo == 0 {
		return -1, 0, fmt.Errorf("GBM makes no linear buffer of %d x %d bytes", pitch, rows)
	}
	defer g.destroy(bo) // the dma-buf keeps the memory
	fd := g.fd(bo)
	if fd < 0 {
		return -1, 0, errors.New("GBM shares no dma-buf")
	}
	return int(fd), g.stride(bo), nil
}

// importFD makes resource res of a buffer that bacon has (a dma-buf of
// scanout, or a memfd): Venus imports it when the guest's gralloc buffer is
// one. virglrenderer keeps fd if it takes it.
func (r *renderer) importFD(res uint32, fd int, size uint64) int32 {
	if r.importBlob == nil {
		return -int32(unix.ENOSYS)
	}
	typ := uint32(fdTypeDmabuf)
	var st unix.Stat_t
	if unix.Fstat(fd, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG {
		typ = fdTypeShm // a memfd
	}
	return r.importBlob(&importArgs{res: res, mem: blobMemHost3D, fdType: typ, fd: int32(fd), size: size})
}
