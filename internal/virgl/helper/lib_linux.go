//go:build amd64 || arm64

package helper

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

const (
	libName    = "libvirglrenderer.so.1"
	serverName = "virgl_render_server"

	// howToInstall ends the errors about what is missing.
	howToInstall = "install libvirglrenderer1 and virgl-server (Debian, Ubuntu) or virglrenderer (Fedora, Arch), and a Vulkan driver (mesa-vulkan-drivers)"
)

// findLibrary returns the library to load: $BACON_VIRGL_LIB, or its name,
// which the dynamic linker looks up.
func findLibrary() (string, error) {
	p := os.Getenv("BACON_VIRGL_LIB")
	if p == "" {
		return libName, nil
	}
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("BACON_VIRGL_LIB: %w", err)
	}
	return filepath.Abs(p)
}

// The parts of virglrenderer.h used here (callbacks version 3), as in
// virgl_cgo.go.
const (
	flagThreadSync    = 1 << 1
	flagVenus         = 1 << 6
	flagNoVirgl       = 1 << 7
	flagAsyncFenceCB  = 1 << 8
	flagRenderServer  = 1 << 9
	capsetVenus       = 4
	fdTypeDmabuf      = 1
	fdTypeOpaque      = 2
	fdTypeShm         = 3
	maxCapset         = 64 << 10
	callbacksVersion3 = 3
)

type callbacks struct {
	version           int32
	writeFence        uintptr
	createGLContext   uintptr
	destroyGLContext  uintptr
	makeCurrent       uintptr
	getDrmFd          uintptr
	writeContextFence uintptr
	getServerFd       uintptr
	getEGLDisplay     uintptr
}

// importArgs is struct virgl_renderer_resource_import_blob_args.
type importArgs struct {
	res, mem, fdType uint32
	fd               int32
	size             uint64
}

type blobArgs struct {
	res, ctx, mem, flags uint32
	id, size             uint64
	iov                  uintptr
	numIov               uint32
}

// The library keeps the pointer to its callbacks.
var cbs callbacks

// renderer is the loaded library.
type renderer struct {
	init       func(cookie uintptr, flags int32, cbs *callbacks) int32
	ctxCreate  func(id, flags, nameLen uint32, name *byte) int32
	ctxDestroy func(id uint32)
	submitCmd  func(buf unsafe.Pointer, ctx int32, dwords int32) int32
	getCapSet  func(set uint32, ver, size *uint32)
	fillCaps   func(set, ver uint32, caps unsafe.Pointer)
	blob       func(*blobArgs) int32
	exportBlob func(res uint32, fdType *uint32, fd *int32) int32
	mapRes     func(res uint32, p *uintptr, size *uint64) int32
	unmapRes   func(res uint32) int32
	unref      func(res uint32)
	attach     func(ctx, res int32)
	detach     func(ctx, res int32)
	ctxFence   func(ctx, flags, ring uint32, id uint64) int32
	mapInfo    func(res uint32, info *uint32) int32 // or nil
	importBlob func(*importArgs) int32              // or nil

	gbm *gbm // the scanout buffers' allocator, once asked for
}

func load(lib string, fence func(ctx, ring uint32, id uint64)) (*renderer, error) {
	h, err := purego.Dlopen(lib, purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return nil, fmt.Errorf("%w; %s", err, howToInstall)
	}
	r := &renderer{}
	for _, f := range []struct {
		fn   any
		name string
	}{
		{&r.init, "init"}, {&r.ctxCreate, "context_create_with_flags"}, {&r.ctxDestroy, "context_destroy"},
		{&r.submitCmd, "submit_cmd"}, {&r.getCapSet, "get_cap_set"}, {&r.fillCaps, "fill_caps"},
		{&r.blob, "resource_create_blob"}, {&r.exportBlob, "resource_export_blob"},
		{&r.mapRes, "resource_map"}, {&r.unmapRes, "resource_unmap"}, {&r.unref, "resource_unref"},
		{&r.attach, "ctx_attach_resource"}, {&r.detach, "ctx_detach_resource"}, {&r.ctxFence, "context_create_fence"},
	} {
		sym, err := purego.Dlsym(h, "virgl_renderer_"+f.name)
		if err != nil {
			return nil, fmt.Errorf("%s is too old (1.0 or newer is needed): %w", lib, err)
		}
		purego.RegisterFunc(f.fn, sym)
	}
	if sym, err := purego.Dlsym(h, "virgl_renderer_resource_get_map_info"); err == nil {
		purego.RegisterFunc(&r.mapInfo, sym)
	}
	if sym, err := purego.Dlsym(h, "virgl_renderer_resource_import_blob"); err == nil {
		purego.RegisterFunc(&r.importBlob, sym)
	}
	cbs = callbacks{
		version:    callbacksVersion3,
		writeFence: purego.NewCallback(func(cookie uintptr, fence uint32) {}),
		writeContextFence: purego.NewCallback(func(cookie uintptr, ctx, ring uint32, id uint64) {
			fence(ctx, ring, id)
		}),
	}
	server := serverEnv(lib)
	// THREAD_SYNC with ASYNC_FENCE_CB: the render server's proxy retires
	// fences on a sync thread of its own, which calls writeContextFence.
	// Without it nothing retires them but virgl_renderer_poll, which
	// nothing calls: no fence of a ring ever signals (Android's Venus waits
	// on them; compute programs that poll the GPU's feedback did not).
	if ret := r.init(0, flagVenus|flagNoVirgl|flagRenderServer|flagThreadSync|flagAsyncFenceCB, &cbs); ret != 0 {
		return nil, fmt.Errorf("virglrenderer does not start (%d): it has no Venus (Vulkan) support, or %s is missing%s; %s", ret, serverName, server, howToInstall)
	}
	if len(r.capset(capsetVenus)) == 0 {
		return nil, errors.New("virglrenderer has no Venus (Vulkan) support; " + howToInstall)
	}
	return r, nil
}

// serverEnv has virglrenderer start the render server that is beside the
// library, if one is and nothing else is asked for; otherwise it knows where
// its distribution puts it. It returns what to say about the place.
func serverEnv(lib string) string {
	const env = "RENDER_SERVER_EXEC_PATH"
	if p := os.Getenv(env); p != "" {
		return " (" + p + ")"
	}
	if filepath.IsAbs(lib) {
		dir := filepath.Dir(lib)
		for _, up := range []string{"..", "../.."} { // lib/, lib/aarch64-linux-gnu/
			p := filepath.Join(dir, up, "libexec", serverName)
			if _, err := os.Stat(p); err == nil {
				os.Setenv(env, p)
				return " (" + p + ")"
			}
		}
	}
	return ""
}

func (r *renderer) capset(id uint32) []byte {
	var ver, size uint32
	r.getCapSet(id, &ver, &size)
	if size == 0 || size > maxCapset {
		return nil
	}
	b := make([]byte, size)
	r.fillCaps(id, 0, unsafe.Pointer(&b[0]))
	return b
}

func (r *renderer) createContext(id, capset uint32, name string) int32 {
	b := append([]byte(name), 0)
	return r.ctxCreate(id, capset, uint32(len(name)), &b[0])
}

func (r *renderer) submit(ctx uint32, cmd []byte) int32 {
	if len(cmd) < 4 {
		return -int32(unix.EINVAL)
	}
	return r.submitCmd(unsafe.Pointer(&cmd[0]), int32(ctx), int32(len(cmd)/4))
}

func (r *renderer) createBlob(res, ctx, mem, flags uint32, id, size uint64) int32 {
	return r.blob(&blobArgs{res: res, ctx: ctx, mem: mem, flags: flags, id: id, size: size})
}

// export returns a descriptor of resource res that others can map, and where
// in it the resource begins.
// cache returns how a resource is to be accessed by the CPU (map_info: 1
// cached, 2 uncached, 3 write-combined), 0 if virglrenderer does not say.
func (r *renderer) cache(res uint32) uint64 {
	var info uint32
	if r.mapInfo == nil || r.mapInfo(res, &info) != 0 {
		return 0
	}
	return uint64(info & 0x0f)
}

func (r *renderer) export(res uint32) (int, uint64, error) {
	typ, fd := uint32(0), int32(-1)
	if ret := r.exportBlob(res, &typ, &fd); ret != 0 || fd < 0 {
		return -1, 0, fmt.Errorf("virglrenderer does not share the resource (%d)", ret)
	}
	if typ == fdTypeDmabuf || typ == fdTypeShm {
		return int(fd), 0, nil
	}
	off, err := r.opaque(res, int(fd))
	if err != nil {
		unix.Close(int(fd))
		return -1, 0, fmt.Errorf("the GPU driver cannot share its memory (no dma-buf): %w", err)
	}
	return int(fd), off, nil
}

// opaque is for memory that only Vulkan is meant to understand. That of
// Mesa's software renderer is a memfd all the same (its dma-bufs need
// /dev/udmabuf, which is often root's). Where in it the memory begins shows
// once Vulkan has mapped it here.
func (r *renderer) opaque(res uint32, fd int) (uint64, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return 0, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return 0, errors.New("its descriptor is not a file")
	}
	var p uintptr
	var size uint64
	if ret := r.mapRes(res, &p, &size); ret != 0 {
		return 0, fmt.Errorf("map: %d", ret)
	}
	defer r.unmapRes(res)
	f, err := os.Open("/proc/self/maps")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	for s := bufio.NewScanner(f); s.Scan(); {
		if off, ok := mapsOffset(s.Text(), uint64(p), st.Ino); ok {
			return off, nil
		}
	}
	return 0, errors.New("its descriptor is not what it maps")
}

// mapsOffset returns where in file ino address p is, if line of
// /proc/self/maps is the shared mapping that has it.
func mapsOffset(line string, p, ino uint64) (uint64, bool) {
	var lo, hi, off, i uint64
	var perm, dev string
	if n, _ := fmt.Sscanf(line, "%x-%x %s %x %s %d", &lo, &hi, &perm, &off, &dev, &i); n != 6 {
		return 0, false
	}
	if p < lo || p >= hi || i != ino || !strings.HasSuffix(perm, "s") {
		return 0, false
	}
	return off + p - lo, true
}
