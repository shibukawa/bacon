//go:build darwin && cgo

package virgl

/*
#cgo LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <sys/uio.h>

// The parts of virglrenderer.h used here (callbacks version 3). The library
// is opened with dlopen, so its header is not needed to build bacon.

struct vr_callbacks {
	int version;
	void (*write_fence)(void *cookie, uint32_t fence);
	void *create_gl_context;
	void *destroy_gl_context;
	void *make_current;
	int (*get_drm_fd)(void *cookie);
	void (*write_context_fence)(void *cookie, uint32_t ctx_id, uint32_t ring_idx, uint64_t fence_id);
	int (*get_server_fd)(void *cookie, uint32_t version);
	void *get_egl_display;
};

struct vr_blob_args {
	uint32_t res_handle;
	uint32_t ctx_id;
	uint32_t blob_mem;
	uint32_t blob_flags;
	uint64_t blob_id;
	uint64_t size;
	const struct iovec *iovecs;
	uint32_t num_iovs;
};

#define VR_NO_VIRGL       (1 << 7)
#define VR_ASYNC_FENCE_CB (1 << 8)
#define VR_RENDER_SERVER  (1 << 9)
#define VR_VENUS          (1 << 6)

static int (*p_init)(void *, int, struct vr_callbacks *);
static int (*p_ctx_create)(uint32_t, uint32_t, uint32_t, const char *);
static void (*p_ctx_destroy)(uint32_t);
static int (*p_submit)(void *, int, int);
static void (*p_get_cap_set)(uint32_t, uint32_t *, uint32_t *);
static void (*p_fill_caps)(uint32_t, uint32_t, void *);
static int (*p_create_blob)(const struct vr_blob_args *);
static int (*p_map)(uint32_t, void **, uint64_t *);
static int (*p_unmap)(uint32_t);
static void (*p_unref)(uint32_t);
static void (*p_attach)(int, int);
static void (*p_detach)(int, int);
static int (*p_ctx_fence)(uint32_t, uint32_t, uint32_t, uint64_t);
static int (*p_map_info)(uint32_t, uint32_t *);

extern void baconVirglContextFence(uint32_t ctx_id, uint32_t ring_idx, uint64_t fence_id);

static void write_fence(void *cookie, uint32_t fence) {}
static void write_context_fence(void *cookie, uint32_t ctx_id, uint32_t ring_idx, uint64_t fence_id) {
	baconVirglContextFence(ctx_id, ring_idx, fence_id);
}

static struct vr_callbacks cbs = {
	.version = 3,
	.write_fence = write_fence,
	.write_context_fence = write_context_fence,
};

static const char *vr_load(const char *path) {
	void *h = dlopen(path, RTLD_NOW | RTLD_LOCAL);
	if (!h)
		return dlerror();
#define SYM(p, name) if (!(*(void **)&p = dlsym(h, name))) return "missing " name;
	SYM(p_init, "virgl_renderer_init")
	SYM(p_ctx_create, "virgl_renderer_context_create_with_flags")
	SYM(p_ctx_destroy, "virgl_renderer_context_destroy")
	SYM(p_submit, "virgl_renderer_submit_cmd")
	SYM(p_get_cap_set, "virgl_renderer_get_cap_set")
	SYM(p_fill_caps, "virgl_renderer_fill_caps")
	SYM(p_create_blob, "virgl_renderer_resource_create_blob")
	SYM(p_map, "virgl_renderer_resource_map")
	SYM(p_unmap, "virgl_renderer_resource_unmap")
	SYM(p_unref, "virgl_renderer_resource_unref")
	SYM(p_attach, "virgl_renderer_ctx_attach_resource")
	SYM(p_detach, "virgl_renderer_ctx_detach_resource")
	SYM(p_ctx_fence, "virgl_renderer_context_create_fence")
	SYM(p_map_info, "virgl_renderer_resource_get_map_info")
#undef SYM
	return NULL;
}

static int vr_init(void) {
	return p_init(NULL, VR_VENUS | VR_NO_VIRGL | VR_RENDER_SERVER | VR_ASYNC_FENCE_CB, &cbs);
}
static int vr_ctx_create(uint32_t id, uint32_t capset, const char *name) {
	return p_ctx_create(id, capset, strlen(name), name);
}
static void vr_ctx_destroy(uint32_t id) { p_ctx_destroy(id); }
static int vr_submit(void *buf, uint32_t ctx, uint32_t ndw) { return p_submit(buf, ctx, ndw); }
static void vr_get_cap_set(uint32_t set, uint32_t *ver, uint32_t *size) { p_get_cap_set(set, ver, size); }
static void vr_fill_caps(uint32_t set, uint32_t ver, void *buf) { p_fill_caps(set, ver, buf); }
static int vr_create_blob(uint32_t res, uint32_t ctx, uint32_t mem, uint32_t flags, uint64_t id, uint64_t size) {
	struct vr_blob_args a = {res, ctx, mem, flags, id, size, NULL, 0};
	return p_create_blob(&a);
}
static int vr_map(uint32_t res, void **p, uint64_t *size) { return p_map(res, p, size); }
static int vr_unmap(uint32_t res) { return p_unmap(res); }
static void vr_unref(uint32_t res) { p_unref(res); }
static void vr_attach(uint32_t ctx, uint32_t res) { p_attach(ctx, res); }
static void vr_detach(uint32_t ctx, uint32_t res) { p_detach(ctx, res); }
static int vr_ctx_fence(uint32_t ctx, uint32_t flags, uint32_t ring, uint64_t id) { return p_ctx_fence(ctx, flags, ring, id); }
*/
import "C"

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"
)

// Supported reports whether this build can drive virglrenderer.
const Supported = true

var (
	initOnce sync.Once
	initErr  error

	fenceMu sync.Mutex
	fenceCB = map[uint32]func(ring uint32, id uint64){}
)

// libraryPaths lists where virglrenderer is looked for: $BACON_VIRGL_LIB,
// next to the executable (lib/ beside bin/, as the installer puts it), then
// Homebrew's prefixes.
func libraryPaths() []string {
	var l []string
	if p := os.Getenv("BACON_VIRGL_LIB"); p != "" {
		l = append(l, p)
	}
	if p := besideExe(); p != "" {
		l = append(l, p)
	}
	return append(l, "/opt/homebrew/lib/libvirglrenderer.1.dylib", "/usr/local/lib/libvirglrenderer.1.dylib")
}

// besideExe is lib/libvirglrenderer.1.dylib beside the bin/ directory of this
// program, through links such as /usr/local/bin/bacon.
func besideExe() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return filepath.Join(filepath.Dir(exe), "..", "lib", "libvirglrenderer.1.dylib")
}

// The process of a container runs a hard link to bacon in the image store
// (procname.Exe), without lib/ beside it: it finds the library in
// BACON_VIRGL_LIB, which bacon sets when the library is beside it.
func init() {
	if os.Getenv("BACON_VIRGL_LIB") != "" {
		return
	}
	if p := besideExe(); p != "" {
		if _, err := os.Stat(p); err == nil {
			os.Setenv("BACON_VIRGL_LIB", p)
		}
	}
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

// Init loads virglrenderer and starts the Venus renderer. The render server
// (virgl_render_server) is found where the library was built to look, or
// at $RENDER_SERVER_EXEC_PATH.
func Init() error {
	initOnce.Do(func() {
		var msgs []string
		lib := ""
		for _, p := range libraryPaths() {
			cp := C.CString(p)
			e := C.vr_load(cp)
			C.free(unsafe.Pointer(cp))
			if e == nil {
				lib = p
				break
			}
			msgs = append(msgs, C.GoString(e))
		}
		if lib == "" {
			initErr = fmt.Errorf("%w: %v", ErrUnavailable, msgs)
			return
		}
		serverEnv(lib)
		if r := C.vr_init(); r != 0 {
			initErr = fmt.Errorf("%w: virgl_renderer_init: %d", ErrUnavailable, int(r))
			return
		}
		var ver, size C.uint32_t
		C.vr_get_cap_set(CapsetVenus, &ver, &size)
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

//export baconVirglContextFence
func baconVirglContextFence(ctx C.uint32_t, ring C.uint32_t, id C.uint64_t) {
	fenceMu.Lock()
	cb := fenceCB[uint32(ctx)]
	fenceMu.Unlock()
	if cb != nil {
		cb(uint32(ring), uint64(id))
	}
}

// Capset returns the capability set id (version 0).
func Capset(id uint32) []byte {
	var ver, size C.uint32_t
	C.vr_get_cap_set(C.uint32_t(id), &ver, &size)
	if size == 0 {
		return nil
	}
	b := C.malloc(C.size_t(size))
	defer C.free(b)
	C.memset(b, 0, C.size_t(size))
	C.vr_fill_caps(C.uint32_t(id), 0, b)
	return C.GoBytes(b, C.int(size))
}

// CreateContext creates a rendering context. fence runs, on a renderer
// thread, as each fence of the context signals.
func CreateContext(id, capset uint32, name string, fence func(ring uint32, fenceID uint64)) error {
	fenceMu.Lock()
	fenceCB[id] = fence
	fenceMu.Unlock()
	cn := C.CString(name)
	defer C.free(unsafe.Pointer(cn))
	if r := C.vr_ctx_create(C.uint32_t(id), C.uint32_t(capset), cn); r != 0 {
		fenceMu.Lock()
		delete(fenceCB, id)
		fenceMu.Unlock()
		return fmt.Errorf("virgl: create context: %d", int(r))
	}
	return nil
}

// DestroyContext destroys a context; its fence callback is not called again.
func DestroyContext(id uint32) {
	C.vr_ctx_destroy(C.uint32_t(id))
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
	p := C.CBytes(cmd)
	defer C.free(p)
	if r := C.vr_submit(p, C.uint32_t(ctx), C.uint32_t(len(cmd)/4)); r != 0 {
		return fmt.Errorf("virgl: submit: %d", int(r))
	}
	return nil
}

// CreateFence creates a fence on a ring of a context; it signals once the
// commands submitted before it are done.
func CreateFence(ctx, ring uint32, id uint64) error {
	if r := C.vr_ctx_fence(C.uint32_t(ctx), 0, C.uint32_t(ring), C.uint64_t(id)); r != 0 {
		return fmt.Errorf("virgl: create fence: %d", int(r))
	}
	return nil
}

// CreateBlob creates resource res from blob id of a context.
func CreateBlob(res, ctx, mem, flags uint32, id, size uint64) error {
	if r := C.vr_create_blob(C.uint32_t(res), C.uint32_t(ctx), C.uint32_t(mem), C.uint32_t(flags), C.uint64_t(id), C.uint64_t(size)); r != 0 {
		return fmt.Errorf("virgl: create blob: %d", int(r))
	}
	C.vr_attach(C.uint32_t(ctx), C.uint32_t(res))
	return nil
}

// Attach makes a resource usable in a context.
func Attach(ctx, res uint32) { C.vr_attach(C.uint32_t(ctx), C.uint32_t(res)) }

// Detach undoes Attach.
func Detach(ctx, res uint32) { C.vr_detach(C.uint32_t(ctx), C.uint32_t(res)) }

// Map maps a resource into this process.
func Map(res uint32) (uintptr, uint64, error) {
	var p unsafe.Pointer
	var size C.uint64_t
	if r := C.vr_map(C.uint32_t(res), &p, &size); r != 0 {
		return 0, 0, fmt.Errorf("virgl: map: %d", int(r))
	}
	return uintptr(p), uint64(size), nil
}

// Unmap undoes Map.
func Unmap(res uint32) { C.vr_unmap(C.uint32_t(res)) }

// Unref destroys a resource.
func Unref(res uint32) { C.vr_unref(C.uint32_t(res)) }
