package virgl

// On Windows virglrenderer.dll (from bacon-contrib, with patches) serves
// Venus in this process, without a render server: a blob is the memory that
// vkMapMemory gave the context, not a file or section of its own. A guest can
// have such memory freed while it is mapped; OnGone is for that.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/shibukawa/bacon/internal/progdir"
)

// Supported reports whether this build can drive virglrenderer.
const Supported = true

const library = "virglrenderer.dll"

// Flags of virgl_renderer_init.
const (
	initVenus        = 1 << 6
	initNoVirgl      = 1 << 7
	initAsyncFenceCB = 1 << 8
)

// callbacks is struct virgl_renderer_callbacks (version 3).
type callbacks struct {
	version           int32
	writeFence        uintptr
	gl                [3]uintptr
	getDRMFD          uintptr
	writeContextFence uintptr
	getServerFD       uintptr
	getEGLDisplay     uintptr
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
	cbs      callbacks // the library keeps the pointer

	// callMu is held in every call: without the render server, the library
	// expects its functions to be called by one thread at a time. Its
	// callbacks run in other threads, and in these calls, and do not take it.
	callMu sync.Mutex

	fenceMu sync.Mutex
	fenceCB = map[uint32]func(ring uint32, id uint64){}

	mapMu sync.Mutex
	maps  = map[uintptr]*mapping{}     // by address
	byRes = map[uint32]*mapping{}      // the same, by resource
	fn    = map[string]*windows.Proc{} // functions of the library, without the prefix
)

// mapping is a mapped resource.
type mapping struct {
	addr   uintptr
	gone   bool // its memory is, or is about to be
	onGone func()
}

// Locate returns the library: $BACON_VIRGL_LIB, or virglrenderer.dll beside
// bacon.exe.
func Locate() (string, error) {
	p := os.Getenv("BACON_VIRGL_LIB")
	if p == "" {
		p = filepath.Join(progdir.Dir(), library)
	}
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return filepath.Abs(p)
}

// Init loads virglrenderer and starts the Venus renderer.
func Init() error {
	initOnce.Do(func() { initErr = start() })
	return initErr
}

func start() error {
	path, err := Locate()
	if err != nil {
		return err
	}
	// vulkan-1.dll, which it needs, comes with the GPU's driver; only from
	// the system's directory.
	h, err := windows.LoadLibraryEx(path, 0, windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	if err != nil {
		return fmt.Errorf("%w: %s (a GPU driver with Vulkan must be installed): %v", ErrUnavailable, path, err)
	}
	dll := &windows.DLL{Name: path, Handle: h}
	for _, n := range []string{"init", "context_create_with_flags", "context_destroy", "submit_cmd", "get_cap_set", "fill_caps",
		"resource_create_blob", "resource_map", "resource_unmap", "resource_unref", "ctx_attach_resource", "ctx_detach_resource",
		"context_create_fence", "set_blob_gone_callback"} {
		p, err := dll.FindProc("virgl_renderer_" + n)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		fn[n] = p
	}
	if p, err := dll.FindProc("virgl_renderer_resource_import_win32"); err == nil {
		fn["resource_import_win32"] = p // virglrenderer-1.3.0-5 and later
	}
	call("set_blob_gone_callback", windows.NewCallback(blobGone))
	cbs = callbacks{
		version:           3,
		writeFence:        windows.NewCallback(func(cookie, fence uintptr) uintptr { return 0 }),
		writeContextFence: windows.NewCallback(contextFence),
	}
	if r := call("init", 0, initVenus|initNoVirgl|initAsyncFenceCB, uintptr(unsafe.Pointer(&cbs))); r != 0 {
		return fmt.Errorf("%w: virgl_renderer_init: %d", ErrUnavailable, r)
	}
	// Its log (after init, which sets a handler of its own), which would go to its C runtime's stderr, through this
	// process's: warnings and errors, and the rest with BACON_TRACE_VIRGL.
	if p, err := dll.FindProc("virgl_set_log_callback"); err == nil {
		p.Call(windows.NewCallback(logLine), 0, 0)
	}
	if capsetSize(CapsetVenus) == 0 {
		return fmt.Errorf("%w: no Venus capset", ErrUnavailable)
	}
	return nil
}

var traceVirgl = os.Getenv("BACON_TRACE_VIRGL") != ""

// logLine is virglrenderer's log callback: level, a C string, user data.
func logLine(level, msg, _ uintptr) uintptr {
	if level < 2 /* VIRGL_LOG_LEVEL_WARNING */ && !traceVirgl || msg == 0 {
		return 0
	}
	fmt.Fprintf(os.Stderr, "virglrenderer: %s", windows.BytePtrToString(*(**byte)(unsafe.Pointer(&msg))))
	return 0
}

// call calls a function of the library that returns an int or nothing.
func call(name string, args ...uintptr) int32 {
	callMu.Lock()
	defer callMu.Unlock()
	r, _, _ := fn[name].Call(args...)
	return int32(r)
}

// contextFence is write_context_fence. It runs in threads of the library.
func contextFence(cookie, ctx, ring, id uintptr) uintptr {
	fenceMu.Lock()
	cb := fenceCB[uint32(ctx)]
	fenceMu.Unlock()
	if cb != nil {
		cb(uint32(ring), uint64(id))
	}
	return 0
}

// blobGone runs just before the memory at addr goes away.
func blobGone(addr uintptr) uintptr {
	mapMu.Lock()
	m := maps[addr]
	var f func()
	if m != nil {
		f, m.gone, m.onGone = m.onGone, true, nil
		delete(maps, addr)
	}
	mapMu.Unlock()
	if f != nil {
		f()
	}
	return 0
}

func capsetSize(id uint32) uint32 {
	var ver, size uint32
	call("get_cap_set", uintptr(id), uintptr(unsafe.Pointer(&ver)), uintptr(unsafe.Pointer(&size)))
	return size
}

// Capset returns the capability set id (version 0).
func Capset(id uint32) []byte {
	size := capsetSize(id)
	if size == 0 {
		return nil
	}
	b := make([]byte, size)
	call("fill_caps", uintptr(id), 0, uintptr(unsafe.Pointer(&b[0])))
	return b
}

// CreateContext creates a rendering context. fence runs, on a renderer
// thread, as each fence of the context signals; it must not call this
// package.
func CreateContext(id, capset uint32, name string, fence func(ring uint32, fenceID uint64)) error {
	name = strings.ReplaceAll(name, "\x00", "")
	fenceMu.Lock()
	fenceCB[id] = fence
	fenceMu.Unlock()
	b := append([]byte(name), 0)
	if r := call("context_create_with_flags", uintptr(id), uintptr(capset), uintptr(len(name)), uintptr(unsafe.Pointer(&b[0]))); r != 0 {
		fenceMu.Lock()
		delete(fenceCB, id)
		fenceMu.Unlock()
		return fmt.Errorf("virgl: create context: %d", r)
	}
	return nil
}

// DestroyContext destroys a context; its fence callback is not called again.
func DestroyContext(id uint32) {
	call("context_destroy", uintptr(id))
	fenceMu.Lock()
	delete(fenceCB, id)
	fenceMu.Unlock()
}

// Submit runs a command stream in a context. Its length must be a multiple
// of 4.
func Submit(ctx uint32, cmd []byte) error {
	if len(cmd) == 0 {
		return nil
	}
	if r := call("submit_cmd", uintptr(unsafe.Pointer(&cmd[0])), uintptr(ctx), uintptr(len(cmd)/4)); r != 0 {
		return fmt.Errorf("virgl: submit: %d", r)
	}
	return nil
}

// CreateFence creates a fence on a ring of a context; it signals once the
// commands submitted before it are done.
func CreateFence(ctx, ring uint32, id uint64) error {
	if r := call("context_create_fence", uintptr(ctx), 0, uintptr(ring), uintptr(id)); r != 0 {
		return fmt.Errorf("virgl: create fence: %d", r)
	}
	return nil
}

// CreateBlob creates resource res from blob id of a context.
func CreateBlob(res, ctx, mem, flags uint32, id, size uint64) error {
	a := blobArgs{res: res, ctx: ctx, mem: mem, flags: flags, id: id, size: size}
	if r := call("resource_create_blob", uintptr(unsafe.Pointer(&a))); r != 0 {
		return fmt.Errorf("virgl: create blob: %d", r)
	}
	Attach(ctx, res)
	return nil
}

// Attach makes a resource usable in a context.
func Attach(ctx, res uint32) {
	call("ctx_attach_resource", uintptr(ctx), uintptr(res))
}

// Detach undoes Attach.
func Detach(ctx, res uint32) { call("ctx_detach_resource", uintptr(ctx), uintptr(res)) }

// Map maps a resource into this process. OnGone tells when the memory goes
// away before Unmap.
func Map(res uint32) (uintptr, uint64, error) {
	var addr uintptr
	var size uint64
	callMu.Lock()
	defer callMu.Unlock()
	if r, _, _ := fn["resource_map"].Call(uintptr(res), uintptr(unsafe.Pointer(&addr)), uintptr(unsafe.Pointer(&size))); int32(r) != 0 || addr == 0 {
		return 0, 0, fmt.Errorf("virgl: map: %d", int32(r))
	}
	m := &mapping{addr: addr}
	mapMu.Lock()
	maps[addr], byRes[res] = m, m
	mapMu.Unlock()
	return addr, size, nil
}

// OnGone has f called just before the memory of the mapped resource goes
// away, at once if it has. f must not call this package.
func OnGone(res uint32, f func()) {
	mapMu.Lock()
	m := byRes[res]
	gone := m == nil || m.gone
	if !gone {
		m.onGone = f
	}
	mapMu.Unlock()
	if gone {
		f()
	}
}

// File returns nil: here a resource is memory of this process, not a file.
func File(res uint32) (*os.File, int64) { return nil, 0 }

// Cache says how a mapped resource is to be accessed: here always through
// the caches (the hypervisor keeps the GPU's memory coherent, as far as was
// tried).
func Cache(res uint32) uint32 { return CacheCached }

// Unmap undoes Map.
func Unmap(res uint32) {
	mapMu.Lock()
	if m := byRes[res]; m != nil {
		delete(byRes, res)
		if maps[m.addr] == m {
			delete(maps, m.addr)
		}
	}
	mapMu.Unlock()
	call("resource_unmap", uintptr(res))
}

// Unref destroys a resource.
func Unref(res uint32) { call("resource_unref", uintptr(res)) }

// ImportShm is for macOS, where the render server imports a screen's shared
// memory as host memory.
func ImportShm(uint32, *os.File, uint64) error { return ErrUnavailable }

// importWin32Args is struct virgl_renderer_resource_import_win32_args.
type importWin32Args struct {
	res, memType uint32
	size         uint64
	handle       uintptr
	uuid         [16]byte
}

// ImportGPUMemory makes resource res of Vulkan memory of the GPU of uuid
// (a buffer of the screen, which the guest shares as a dma-buf): handle is
// its NT handle (VK_EXTERNAL_MEMORY_HANDLE_TYPE_OPAQUE_WIN32_BIT), which
// stays the caller's, and memType and size are those it was allocated with.
// Venus imports it where the guest imports the dma-buf. A virglrenderer
// without virgl_renderer_resource_import_win32 cannot.
func ImportGPUMemory(res uint32, handle uintptr, memType uint32, size uint64, uuid [16]byte) error {
	if fn["resource_import_win32"] == nil {
		return fmt.Errorf("%w: this virglrenderer.dll does not import screen buffers", ErrUnavailable)
	}
	a := importWin32Args{res: res, memType: memType, size: size, handle: handle, uuid: uuid}
	if r := call("resource_import_win32", uintptr(unsafe.Pointer(&a))); r != 0 {
		return fmt.Errorf("virgl: import: %d", r)
	}
	return nil
}

// ScreensGPU says why the GPU cannot draw Android's windows, nil if it can:
// it can where the virglrenderer.dll beside bacon imports
// the screen's buffers (virgl_renderer_resource_import_win32), as Android's
// windows need of Venus. It does not start the library.
func ScreensGPU() error {
	path, err := Locate()
	if err != nil {
		return err
	}
	h, err := windows.LoadLibraryEx(path, 0, windows.DONT_RESOLVE_DLL_REFERENCES)
	if err != nil {
		return fmt.Errorf("virgl: %s: %w", path, err)
	}
	defer windows.FreeLibrary(h)
	if _, err = windows.GetProcAddress(h, "virgl_renderer_resource_import_win32"); err != nil {
		return fmt.Errorf("virgl: %s cannot draw Android's windows (it has no virgl_renderer_resource_import_win32): bacon-contrib's virglrenderer-1.3.0-5 or later has it", path)
	}
	return nil
}

// NewScanout is for Linux, where screens' buffers that the GPU draws into
// are the GPU's.
func NewScanout(pitch, rows uint32) (*os.File, error) { return nil, ErrUnavailable }
