//go:build darwin && arm64

package virgl

// On macOS virglrenderer (from bacon-contrib) runs in this process and starts
// its render server, which runs Vulkan on MoltenVK. It is called through
// purego, so bacon needs no C compiler.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/shibukawa/bacon/internal/progdir"
)

// Supported reports whether this build can drive virglrenderer.
const Supported = true

// Flags of virgl_renderer_init.
const (
	initThreadSync   = 1 << 1
	initVenus        = 1 << 6
	initNoVirgl      = 1 << 7
	initAsyncFenceCB = 1 << 8
	initRenderServer = 1 << 9
)

// callbacks is struct virgl_renderer_callbacks (version 3). The library keeps
// a pointer to it.
type callbacks struct {
	version           int32
	writeFence        uintptr
	gl                [3]uintptr
	getDRMFD          uintptr
	writeContextFence uintptr
	getServerFD       uintptr
	getEGLDisplay     uintptr
}

// importArgs is struct virgl_renderer_resource_import_blob_args.
type importArgs struct {
	res, mem, fdType uint32
	fd               int32
	size             uint64
}

// blobArgs is struct virgl_renderer_resource_create_blob_args.
type blobArgs struct {
	res, ctx, mem, flags uint32
	id, size             uint64
	iovecs               uintptr
	numIovs              uint32
}

var (
	initOnce sync.Once
	initErr  error
	cbs      callbacks
	vr       struct {
		init       func(cookie uintptr, flags int32, cbs *callbacks) int32
		ctxCreate  func(id, capset, nameLen uint32, name *byte) int32
		ctxDestroy func(id uint32)
		submit     func(buf unsafe.Pointer, ctx int32, dwords int32) int32
		getCapSet  func(set uint32, ver, size *uint32)
		fillCaps   func(set, ver uint32, caps unsafe.Pointer)
		blob       func(*blobArgs) int32
		importBlob func(*importArgs) int32
		mapRes     func(res uint32, p *uintptr, size *uint64) int32
		unmapRes   func(res uint32) int32
		unref      func(res uint32)
		attach     func(ctx, res int32)
		detach     func(ctx, res int32)
		ctxFence   func(ctx, flags, ring uint32, id uint64) int32
	}

	fenceMu sync.Mutex

	// callMu serializes the calls into virglrenderer, which is not safe to
	// call from several threads: an unref walks every context while
	// another thread destroys one (processes of a guest ending together
	// crashed bacon in virgl_renderer_resource_unref). The fence callback
	// comes from virglrenderer's own thread and does not take it.
	callMu  sync.Mutex
	fenceCB = map[uint32]func(ring uint32, id uint64){}
)

// libraryPaths lists where virglrenderer is looked for: $BACON_VIRGL_LIB,
// next to the executable (lib/ beside bin/), then Homebrew's prefixes.
func libraryPaths() []string {
	var l []string
	if p := os.Getenv("BACON_VIRGL_LIB"); p != "" {
		l = append(l, p)
	}
	if dir := progdir.Dir(); dir != "" {
		l = append(l, filepath.Join(dir, "..", "lib", "libvirglrenderer.1.dylib"))
	}
	return append(l, "/opt/homebrew/lib/libvirglrenderer.1.dylib", "/usr/local/lib/libvirglrenderer.1.dylib")
}

// Locate returns the first library of libraryPaths that exists, without
// loading it.
func Locate() (string, error) {
	l := libraryPaths()
	for _, p := range l {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("%w: none of %s", ErrUnavailable, strings.Join(l, ", "))
}

// load opens the library at path and finds its functions.
func load(path string) error {
	h, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return err
	}
	for _, f := range []struct {
		fn   any
		name string
	}{
		{&vr.init, "init"}, {&vr.ctxCreate, "context_create_with_flags"}, {&vr.ctxDestroy, "context_destroy"},
		{&vr.submit, "submit_cmd"}, {&vr.getCapSet, "get_cap_set"}, {&vr.fillCaps, "fill_caps"},
		{&vr.blob, "resource_create_blob"}, {&vr.importBlob, "resource_import_blob"}, {&vr.mapRes, "resource_map"}, {&vr.unmapRes, "resource_unmap"},
		{&vr.unref, "resource_unref"}, {&vr.attach, "ctx_attach_resource"}, {&vr.detach, "ctx_detach_resource"},
		{&vr.ctxFence, "context_create_fence"},
	} {
		sym, err := purego.Dlsym(h, "virgl_renderer_"+f.name)
		if err != nil {
			return fmt.Errorf("missing virgl_renderer_%s", f.name)
		}
		purego.RegisterFunc(f.fn, sym)
	}
	return nil
}

// Init loads virglrenderer and starts the Venus renderer. The render server
// (virgl_render_server) is found where the library was built to look, or
// at $RENDER_SERVER_EXEC_PATH.
func Init() error {
	initOnce.Do(func() {
		var msgs []string
		lib := ""
		for _, p := range libraryPaths() {
			if err := load(p); err != nil {
				msgs = append(msgs, err.Error())
				continue
			}
			lib = p
			break
		}
		if lib == "" {
			initErr = fmt.Errorf("%w: %v", ErrUnavailable, msgs)
			return
		}
		serverEnv(lib)
		cbs = callbacks{
			version:    3,
			writeFence: purego.NewCallback(func(cookie uintptr, fence uint32) {}),
			// From a renderer thread (initAsyncFenceCB).
			writeContextFence: purego.NewCallback(func(cookie uintptr, ctx, ring uint32, id uint64) {
				fenceMu.Lock()
				cb := fenceCB[ctx]
				fenceMu.Unlock()
				if cb != nil {
					cb(ring, id)
				}
			}),
		}
		// THREAD_SYNC with ASYNC_FENCE_CB: the proxy's sync thread, woken
		// by the render server, retires fences and calls back. Without it
		// nothing retires them but virgl_renderer_poll, which nothing calls:
		// fences never signal (Vulkan's queue submissions and waits, Android
		// waiting for frames).
		if r := vr.init(0, initVenus|initNoVirgl|initRenderServer|initThreadSync|initAsyncFenceCB, &cbs); r != 0 {
			initErr = fmt.Errorf("%w: virgl_renderer_init: %d", ErrUnavailable, r)
			return
		}
		var ver, size uint32
		vr.getCapSet(CapsetVenus, &ver, &size)
		if size == 0 {
			initErr = fmt.Errorf("%w: no Venus capset", ErrUnavailable)
		}
	})
	return initErr
}

// serverEnv prepares the environment of the render server, which
// virglrenderer starts: it is taken from beside the library if it is there,
// and it opens libvulkan (the Vulkan loader, or MoltenVK) by bare name, which
// dyld finds through DYLD_FALLBACK_LIBRARY_PATH.
func serverEnv(lib string) {
	dir := filepath.Dir(lib)
	if os.Getenv("RENDER_SERVER_EXEC_PATH") == "" {
		p := filepath.Join(dir, "..", "libexec", "virgl_render_server")
		if _, err := os.Stat(p); err == nil {
			os.Setenv("RENDER_SERVER_EXEC_PATH", p)
		}
	}
	if os.Getenv("DYLD_FALLBACK_LIBRARY_PATH") == "" {
		os.Setenv("DYLD_FALLBACK_LIBRARY_PATH", dir+":/opt/homebrew/lib:/usr/local/lib:/usr/lib")
	}
}

// Capset returns the capability set id (version 0).
func Capset(id uint32) []byte {
	callMu.Lock()
	defer callMu.Unlock()
	var ver, size uint32
	vr.getCapSet(id, &ver, &size)
	if size == 0 || size > 1<<20 {
		return nil
	}
	b := make([]byte, size)
	vr.fillCaps(id, 0, unsafe.Pointer(&b[0]))
	return b
}

// CreateContext creates a rendering context. fence runs, on a renderer
// thread, as each fence of the context signals.
func CreateContext(id, capset uint32, name string, fence func(ring uint32, fenceID uint64)) error {
	callMu.Lock()
	defer callMu.Unlock()
	fenceMu.Lock()
	fenceCB[id] = fence
	fenceMu.Unlock()
	b := append([]byte(name), 0)
	if r := vr.ctxCreate(id, capset, uint32(len(name)), &b[0]); r != 0 {
		fenceMu.Lock()
		delete(fenceCB, id)
		fenceMu.Unlock()
		return fmt.Errorf("virgl: create context: %d", r)
	}
	return nil
}

// DestroyContext destroys a context; its fence callback is not called again.
func DestroyContext(id uint32) {
	callMu.Lock()
	defer callMu.Unlock()
	vr.ctxDestroy(id)
	fenceMu.Lock()
	delete(fenceCB, id)
	fenceMu.Unlock()
}

// Submit runs a command stream in a context. Its length must be a multiple
// of 4.
func Submit(ctx uint32, cmd []byte) error {
	callMu.Lock()
	defer callMu.Unlock()
	if len(cmd) == 0 {
		return nil
	}
	if len(cmd) < 4 {
		return errors.New("virgl: submit: short command")
	}
	if r := vr.submit(unsafe.Pointer(&cmd[0]), int32(ctx), int32(len(cmd)/4)); r != 0 {
		return fmt.Errorf("virgl: submit: %d", r)
	}
	return nil
}

// CreateFence creates a fence on a ring of a context; it signals once the
// commands submitted before it are done.
func CreateFence(ctx, ring uint32, id uint64) error {
	callMu.Lock()
	defer callMu.Unlock()
	if r := vr.ctxFence(ctx, 0, ring, id); r != 0 {
		return fmt.Errorf("virgl: create fence: %d", r)
	}
	return nil
}

// CreateBlob creates resource res from blob id of a context.
func CreateBlob(res, ctx, mem, flags uint32, id, size uint64) error {
	callMu.Lock()
	defer callMu.Unlock()
	if r := vr.blob(&blobArgs{res: res, ctx: ctx, mem: mem, flags: flags, id: id, size: size}); r != 0 {
		return fmt.Errorf("virgl: create blob: %d", r)
	}
	vr.attach(int32(ctx), int32(res))
	return nil
}

// ImportShm makes resource res of the size bytes of a POSIX shared memory
// object, f: what the render server maps, so that Venus imports it as host
// memory (a buffer that the guest shares with others, such as a screen's).
// virglrenderer keeps a descriptor of its own; f stays the caller's.
func ImportShm(res uint32, f *os.File, size uint64) error {
	callMu.Lock()
	defer callMu.Unlock()
	fd, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		return fmt.Errorf("virgl: import: %w", err)
	}
	syscall.CloseOnExec(fd)
	if r := vr.importBlob(&importArgs{res: res, mem: BlobMemHost3D, fdType: fdTypeShm, fd: int32(fd), size: size}); r != 0 {
		syscall.Close(fd)
		return fmt.Errorf("virgl: import blob: %d", r)
	}
	return nil
}

// fdTypeShm is VIRGL_RENDERER_BLOB_FD_TYPE_SHM.
const fdTypeShm = 3

// Attach makes a resource usable in a context.
func Attach(ctx, res uint32) {
	callMu.Lock()
	defer callMu.Unlock()
	vr.attach(int32(ctx), int32(res))
}

// Detach undoes Attach.
func Detach(ctx, res uint32) {
	callMu.Lock()
	defer callMu.Unlock()
	vr.detach(int32(ctx), int32(res))
}

// Map maps a resource into this process.
func Map(res uint32) (uintptr, uint64, error) {
	callMu.Lock()
	defer callMu.Unlock()
	var p uintptr
	var size uint64
	if r := vr.mapRes(res, &p, &size); r != 0 {
		return 0, 0, fmt.Errorf("virgl: map: %d", r)
	}
	return p, size, nil
}

// File returns nil: here a resource is memory of this process, not a file.
func File(res uint32) (*os.File, int64) { return nil, 0 }

// Cache says how a mapped resource is to be accessed: here always through
// the caches (the hypervisor keeps the GPU's memory coherent, as far as was
// tried).
func Cache(res uint32) uint32 { return CacheCached }

// Unmap undoes Map.
func Unmap(res uint32) {
	callMu.Lock()
	defer callMu.Unlock()
	vr.unmapRes(res)
}

// Unref destroys a resource.
func Unref(res uint32) {
	callMu.Lock()
	defer callMu.Unlock()
	vr.unref(res)
}

// ImportGPUMemory is for Windows, where virglrenderer imports the screen's
// buffers as the GPU's memory.
func ImportGPUMemory(uint32, uintptr, uint32, uint64, [16]byte) error { return ErrUnavailable }

// ScreensGPU says why the GPU cannot draw Android's windows, nil if it can:
// it can where virglrenderer imports the screen's buffers
// for Venus, as macOS's does (ImportShm).
func ScreensGPU() error { _, err := Locate(); return err }

// NewScanout is for Linux, where screens' buffers that the GPU draws into
// are the GPU's.
func NewScanout(pitch, rows uint32) (*os.File, error) { return nil, ErrUnavailable }
