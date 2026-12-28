//go:build linux && (amd64 || arm64)

package virgl

// On Linux virglrenderer runs in a helper process (package helper, the
// program bacon-gpu), which this file starts and talks to. The library needs
// the C library and the GPU drivers of the distribution, which bacon does not
// load; and what a guest may break there does not reach the container's
// process. Resources are shared memory or dma-bufs, whose descriptors the
// helper sends; the command rings are in them, so the socket carries little.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/shibukawa/bacon/internal/progdir"
	"github.com/shibukawa/bacon/internal/virgl/wire"
)

// Supported reports whether this build can drive virglrenderer.
const Supported = true

const (
	helperName = "bacon-gpu"
	// initTimeout is how long the helper may take to load the GPU drivers.
	initTimeout = time.Minute

	maxRings = 64      // as virglrenderer
	maxBlob  = 1 << 36 // more than any GPU has
	maxName  = 64
)

var (
	initOnce sync.Once
	initErr  error
	theHost  *host
)

// host is the helper as this process sees it.
type host struct {
	c    *wire.Conn
	proc *exec.Cmd

	callMu sync.Mutex // one request with an answer at a time
	seq    uint32
	answer chan *wire.Msg
	dead   chan struct{} // closed when the helper is gone; why says why
	why    error

	mu    sync.Mutex
	ctxs  map[uint32]*context
	blobs map[uint32]*blob
}

type context struct {
	fence func(ring uint32, id uint64)
	last  map[uint32]uint64 // the last fence of each ring
}

type blob struct {
	size  uint64
	mem   []byte   // once mapped
	f     *os.File // what mem maps, from off on
	off   int64
	cache uint32 // CacheCached...
}

// Locate returns the helper program: $BACON_GPU_HELPER, or bacon-gpu beside
// bacon or in ../lib/bacon.
func Locate() (string, error) {
	var l []string
	if p := os.Getenv("BACON_GPU_HELPER"); p != "" {
		l = []string{p}
	} else if dir := progdir.Dir(); dir != "" {
		l = []string{filepath.Join(dir, helperName), filepath.Join(dir, "..", "lib", "bacon", helperName)}
	}
	for _, p := range l {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("%w: bacon's helper program is missing (looked for %s)", ErrUnavailable, strings.Join(l, ", "))
}

// Init starts the helper, which loads virglrenderer and starts the Venus
// renderer. It must run before the process is confined (package lockdown):
// the helper confines itself.
func Init() error {
	initOnce.Do(func() { theHost, initErr = start() })
	if initErr != nil {
		return initErr
	}
	select {
	case <-theHost.dead:
		return theHost.why
	default:
		return nil
	}
}

func start() (*host, error) {
	path, err := Locate()
	if err != nil {
		return nil, err
	}
	p, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("virgl: socketpair: %w", err)
	}
	theirs := os.NewFile(uintptr(p[1]), "gpu-helper")
	cmd := exec.Command(path)
	cmd.Env = helperEnv(os.Environ())
	cmd.Dir = "/"
	cmd.Stderr = os.Stderr
	cmd.ExtraFiles = []*os.File{theirs} // descriptor 3
	// A process group of its own: the helper ends with all that it started
	// (virgl_render_server and its workers), and Ctrl+C is not for it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = cmd.Start()
	theirs.Close()
	if err != nil {
		unix.Close(p[0])
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	h := newHost(wire.New(p[0], wire.MaxAnswer))
	h.proc = cmd
	go h.read()
	select {
	case m := <-h.answer:
		if m.Op != wire.OpInit || m.Err != 0 {
			h.c.Shutdown()
			return nil, fmt.Errorf("%w: %s", ErrUnavailable, printable(m.Data))
		}
		if os.Getenv("BACON_DEBUG") != "" {
			fmt.Fprintf(os.Stderr, "bacon: GPUs: %s\n", printable(m.Data))
		}
		return h, nil
	case <-h.dead:
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, h.why)
	case <-time.After(initTimeout):
		cmd.Process.Kill()
		return nil, fmt.Errorf("%w: the GPU drivers did not start within %v", ErrUnavailable, initTimeout)
	}
}

func newHost(c *wire.Conn) *host {
	return &host{c: c, answer: make(chan *wire.Msg, 1), dead: make(chan struct{}),
		ctxs: map[uint32]*context{}, blobs: map[uint32]*blob{}}
}

// helperEnv is the part of the environment that the GPU drivers may want.
// The rest can hold secrets and is not for a process that works for a guest.
func helperEnv(env []string) []string {
	names := []string{"HOME", "PATH", "LANG", "TZ", "DRI_PRIME", "ENABLE_IMPLICIT_SYNC"}
	prefixes := []string{"LC_", "LD_", "XDG_", "VK_", "VN_", "VKR_", "VIRGL_", "RENDER_SERVER_", "BACON_", "MESA_", "GALLIUM_",
		"RADV_", "AMD_", "ANV_", "INTEL_", "NVK_", "NOUVEAU_", "TU_", "FD_", "PAN", "LP_", "LIBGL_", "LIBDRM_", "__GL", "__NV", "__VK"}
	var l []string
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if slices.Contains(names, name) || slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(name, p) }) {
			l = append(l, kv)
		}
	}
	// The drivers may not write their shader caches (the helper is
	// confined), and no guest should have a part in those of the desktop.
	return append(l, "MESA_SHADER_CACHE_DISABLE=true", "__GL_SHADER_DISK_CACHE=0")
}

// printable makes text of the helper's fit for an error message.
func printable(b []byte) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7F {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(string(b), "?"))
}

// read receives what the helper sends until it ends.
func (h *host) read() {
	for {
		m, err := h.c.Recv()
		if err != nil {
			h.end(err)
			return
		}
		if m.Op == wire.OpFenceDone {
			h.mu.Lock()
			x := h.ctxs[uint32(m.A[0])]
			h.mu.Unlock()
			if x != nil {
				x.fence(uint32(m.A[1]), m.A[2])
			}
			closeFD(m)
			continue
		}
		select {
		case h.answer <- m:
		default: // nobody asked for it
			closeFD(m)
			h.end(errors.New("the GPU helper answers out of turn"))
			return
		}
	}
}

func closeFD(m *wire.Msg) {
	if m.FD != wire.NoFD {
		unix.Close(m.FD)
	}
}

// end is called once, when the helper is gone or must go.
func (h *host) end(err error) {
	h.c.Shutdown() // ends it
	state := ""
	if h.proc != nil {
		// Without this it would stay if it hangs in a driver.
		t := time.AfterFunc(5*time.Second, func() { h.proc.Process.Kill() })
		h.proc.Wait()
		t.Stop()
		state = " (" + h.proc.ProcessState.String() + ")"
	}
	if err == io.EOF {
		h.why = fmt.Errorf("virgl: the GPU helper has ended%s", state)
	} else {
		h.why = fmt.Errorf("virgl: the GPU helper has ended%s: %w", state, err)
	}
	close(h.dead)
	// What waits for the GPU would wait for ever.
	h.mu.Lock()
	ctxs := h.ctxs
	h.ctxs = map[uint32]*context{}
	h.mu.Unlock()
	for _, x := range ctxs {
		for ring, id := range x.last { // only CreateFence writes it, which no longer finds x
			x.fence(ring, id)
		}
	}
}

// call sends a request and waits for its answer.
func (h *host) call(m *wire.Msg) (*wire.Msg, error) {
	m.FD = wire.NoFD
	return h.callFD(m)
}

// callFD is call with m.FD, which stays the caller's.
func (h *host) callFD(m *wire.Msg) (*wire.Msg, error) {
	h.callMu.Lock()
	defer h.callMu.Unlock()
	h.seq++
	if h.seq == 0 {
		h.seq++
	}
	m.Seq = h.seq
	if err := h.c.Send(m); err != nil {
		h.c.Shutdown()
		<-h.dead
		return nil, h.why
	}
	select {
	case r := <-h.answer:
		if r.Seq != m.Seq || r.Op != m.Op {
			closeFD(r)
			h.c.Shutdown()
			return nil, errors.New("virgl: the GPU helper gave another answer")
		}
		if r.Err != 0 {
			closeFD(r)
			return nil, fmt.Errorf("virgl: %s (%d)", printable(r.Data), r.Err)
		}
		return r, nil
	case <-h.dead:
		return nil, h.why
	}
}

// post sends a request that has no answer. If the helper is gone there is
// nothing left to ask for.
func (h *host) post(op uint32, a ...uint64) {
	m := &wire.Msg{Op: op, FD: wire.NoFD}
	copy(m.A[:], a)
	h.c.Send(m)
}

// Capset returns the capability set id (version 0).
func Capset(id uint32) []byte {
	if id != CapsetVenus {
		return nil
	}
	r, err := theHost.call(&wire.Msg{Op: wire.OpCapset, A: [6]uint64{uint64(id)}})
	if err != nil || len(r.Data) == 0 {
		return nil
	}
	closeFD(r)
	return r.Data
}

// CreateContext creates a rendering context. fence runs as each fence of the
// context signals; it must not call this package.
func CreateContext(id, capset uint32, name string, fence func(ring uint32, fenceID uint64)) error {
	return theHost.createContext(id, capset, name, fence)
}

func (h *host) createContext(id, capset uint32, name string, fence func(ring uint32, fenceID uint64)) error {
	h.mu.Lock()
	h.ctxs[id] = &context{fence: fence, last: map[uint32]uint64{}}
	h.mu.Unlock()
	r, err := h.call(&wire.Msg{Op: wire.OpCreate, A: [6]uint64{uint64(id), uint64(capset)}, Data: []byte(name[:min(len(name), maxName)])})
	if err != nil {
		h.mu.Lock()
		delete(h.ctxs, id)
		h.mu.Unlock()
		return fmt.Errorf("create context: %w", err)
	}
	closeFD(r)
	return nil
}

// DestroyContext destroys a context; its fence callback is not called again.
func DestroyContext(id uint32) {
	h := theHost
	h.mu.Lock()
	delete(h.ctxs, id)
	h.mu.Unlock()
	h.post(wire.OpDestroy, uint64(id))
}

// Submit runs a command stream in a context. Its length must be a multiple
// of 4.
func Submit(ctx uint32, cmd []byte) error {
	if len(cmd) == 0 {
		return nil
	}
	if len(cmd)%4 != 0 || len(cmd) > wire.MaxRequest {
		return fmt.Errorf("virgl: commands of %d bytes", len(cmd))
	}
	r, err := theHost.call(&wire.Msg{Op: wire.OpSubmit, A: [6]uint64{uint64(ctx)}, Data: cmd})
	if err != nil {
		return fmt.Errorf("submit: %w", err)
	}
	closeFD(r)
	return nil
}

// CreateFence creates a fence on a ring of a context; it signals once the
// commands submitted before it are done.
func CreateFence(ctx, ring uint32, id uint64) error { return theHost.createFence(ctx, ring, id) }

func (h *host) createFence(ctx, ring uint32, id uint64) error {
	if ring >= maxRings {
		return fmt.Errorf("virgl: create fence: ring %d", ring)
	}
	h.mu.Lock()
	x := h.ctxs[ctx]
	if x != nil {
		x.last[ring] = max(x.last[ring], id)
	}
	h.mu.Unlock()
	if x == nil {
		return errors.New("virgl: create fence: no such context")
	}
	r, err := h.call(&wire.Msg{Op: wire.OpFence, A: [6]uint64{uint64(ctx), uint64(ring), id}})
	if err != nil {
		return fmt.Errorf("create fence: %w", err)
	}
	closeFD(r)
	return nil
}

// CreateBlob creates resource res from blob id of a context.
func CreateBlob(res, ctx, mem, flags uint32, id, size uint64) error {
	if size == 0 || size > maxBlob {
		return fmt.Errorf("virgl: create blob: %d bytes", size)
	}
	h := theHost
	r, err := h.call(&wire.Msg{Op: wire.OpBlob, A: [6]uint64{uint64(res), uint64(ctx), uint64(mem), uint64(flags), id, size}})
	if err != nil {
		return fmt.Errorf("create blob: %w", err)
	}
	closeFD(r)
	h.mu.Lock()
	h.blobs[res] = &blob{size: size}
	h.mu.Unlock()
	return nil
}

// Attach makes a resource usable in a context.
func Attach(ctx, res uint32) { theHost.post(wire.OpAttach, uint64(ctx), uint64(res)) }

// Detach undoes Attach.
func Detach(ctx, res uint32) { theHost.post(wire.OpDetach, uint64(ctx), uint64(res)) }

// Map maps a resource into this process.
func Map(res uint32) (uintptr, uint64, error) { return theHost.mapBlob(res) }

func (h *host) mapBlob(res uint32) (uintptr, uint64, error) {
	h.mu.Lock()
	b := h.blobs[res]
	h.mu.Unlock()
	if b == nil || b.mem != nil {
		return 0, 0, errors.New("virgl: map: no such resource, or mapped")
	}
	r, err := h.call(&wire.Msg{Op: wire.OpExport, A: [6]uint64{uint64(res)}})
	if err != nil {
		return 0, 0, fmt.Errorf("map: %w", err)
	}
	if r.FD == wire.NoFD {
		return 0, 0, errors.New("virgl: map: no descriptor")
	}
	f := os.NewFile(uintptr(r.FD), "gpu-memory")
	off := int64(r.A[0])
	if err := holds(f, off, b.size); err != nil {
		f.Close()
		return 0, 0, fmt.Errorf("virgl: map: %w", err)
	}
	mem, err := unix.Mmap(r.FD, off, int(b.size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		f.Close()
		return 0, 0, fmt.Errorf("virgl: map: %w", err)
	}
	cache := uint32(r.A[1])
	if cache == 0 {
		cache = CacheCached // a helper that does not say
	}
	h.mu.Lock()
	b.mem, b.f, b.off, b.cache = mem, f, off, cache
	h.mu.Unlock()
	return addr(mem), b.size, nil
}

// Cache says how the CPU has to access a mapped resource: CacheCached, or
// CacheUncached or CacheWC for memory that the GPU writes without the CPU's
// caches, which the guest must then not read through them either.
func Cache(res uint32) uint32 {
	h := theHost
	h.mu.Lock()
	defer h.mu.Unlock()
	if b := h.blobs[res]; b != nil && b.cache != 0 {
		return b.cache
	}
	return CacheCached
}

// holds checks that f has size bytes from off on: touching memory past the
// end of a file is a SIGBUS.
func holds(f *os.File, off int64, size uint64) error {
	// The end of a dma-buf is known by seeking only.
	end, err := unix.Seek(int(f.Fd()), 0, unix.SEEK_END)
	if err != nil {
		return err
	}
	if page := int64(os.Getpagesize()); off < 0 || off%page != 0 || off > end || uint64(end-off) < size {
		return fmt.Errorf("%d bytes at %d of %d", size, off, end)
	}
	return nil
}

// File returns the file that a mapped resource is, for others to map, and
// where in the file it begins. It stays this package's; Unmap closes it.
func File(res uint32) (*os.File, int64) {
	h := theHost
	h.mu.Lock()
	defer h.mu.Unlock()
	if b := h.blobs[res]; b != nil {
		return b.f, b.off
	}
	return nil, 0
}

// Unmap undoes Map.
func Unmap(res uint32) {
	h := theHost
	h.mu.Lock()
	defer h.mu.Unlock()
	if b := h.blobs[res]; b != nil && b.mem != nil {
		unix.Munmap(b.mem)
		b.f.Close()
		b.mem, b.f = nil, nil
	}
}

// Unref destroys a resource.
func Unref(res uint32) {
	h := theHost
	h.mu.Lock()
	delete(h.blobs, res)
	h.mu.Unlock()
	h.post(wire.OpUnref, uint64(res))
}

func addr(b []byte) uintptr { return uintptr(unsafe.Pointer(unsafe.SliceData(b))) }

// ImportShm makes resource res of the size bytes of f, a screen's buffer:
// a dma-buf of NewScanout, which Venus imports into the host's GPU, or a
// memfd (where the driver can import host memory, as lavapipe). f stays the
// caller's.
func ImportShm(res uint32, f *os.File, size uint64) error {
	h := theHost
	if h == nil {
		return ErrUnavailable
	}
	_, err := h.callFD(&wire.Msg{Op: wire.OpImport, A: [6]uint64{uint64(res), size}, FD: int(f.Fd())})
	return err
}

// NewScanout makes a screen's buffer on the host's GPU: rows rows of pitch
// bytes, linear, as a dma-buf that this process and viewers map. The GPU
// may want longer rows: then it fails, and the caller has memory of its own.
func NewScanout(pitch, rows uint32) (*os.File, error) {
	h := theHost
	if h == nil {
		return nil, ErrUnavailable
	}
	r, err := h.call(&wire.Msg{Op: wire.OpScanout, A: [6]uint64{uint64(pitch), uint64(rows)}})
	if err != nil {
		return nil, err
	}
	if r.FD == wire.NoFD {
		return nil, errors.New("virgl: scanout: no descriptor")
	}
	f := os.NewFile(uintptr(r.FD), "gpu-scanout")
	if got := uint32(r.A[0]); got != pitch {
		f.Close()
		return nil, fmt.Errorf("virgl: scanout: the GPU's rows are %d bytes, not %d", got, pitch)
	}
	if err := holds(f, 0, uint64(pitch)*uint64(rows)); err != nil {
		f.Close()
		return nil, fmt.Errorf("virgl: scanout: %w", err)
	}
	return f, nil
}

// ImportGPUMemory is for Windows, where virglrenderer imports the screen's
// buffers as the GPU's memory.
func ImportGPUMemory(uint32, uintptr, uint32, uint64, [16]byte) error { return ErrUnavailable }

// howToInstall ends what ScreensGPU says is missing, as in package helper.
const howToInstall = "install libvirglrenderer1 and virgl-server (Debian, Ubuntu) or virglrenderer (Fedora, Arch), and a Vulkan driver (mesa-vulkan-drivers)"

// ScreensGPU says why the GPU cannot draw Android's windows, nil if it can:
// the screen's buffers are then dma-bufs of GBM, which Venus draws into.
// It looks for what the helper needs (the helper, virglrenderer, its
// render server, a Vulkan driver and a render node) without starting it.
func ScreensGPU() error {
	if _, err := Locate(); err != nil {
		return err
	}
	lib, err := findLib()
	if err != nil {
		return err
	}
	if _, err := findServer(lib); err != nil {
		return err
	}
	if !hasVulkanDriver() {
		return errors.New("virgl: no Vulkan driver is installed (no ICD in /usr/share/vulkan/icd.d); " + howToInstall)
	}
	nodes, _ := filepath.Glob("/dev/dri/renderD*")
	if len(nodes) == 0 {
		return errors.New("virgl: the host has no GPU render node (/dev/dri/renderD*)")
	}
	for _, n := range nodes {
		if unix.Access(n, unix.R_OK|unix.W_OK) == nil {
			return nil
		}
	}
	return fmt.Errorf("virgl: %s cannot be opened: add the user to its group (render or video)", strings.Join(nodes, ", "))
}

// libDirs are where the dynamic linker finds libraries without
// LD_LIBRARY_PATH on the distributions that bacon knows.
var libDirs = []string{
	"/usr/lib/x86_64-linux-gnu", "/usr/lib/aarch64-linux-gnu", "/usr/lib64", "/usr/lib",
	"/usr/local/lib/x86_64-linux-gnu", "/usr/local/lib/aarch64-linux-gnu", "/usr/local/lib64", "/usr/local/lib",
	"/lib/x86_64-linux-gnu", "/lib/aarch64-linux-gnu", "/lib64",
}

// findLib returns where libvirglrenderer.so.1 is: $BACON_VIRGL_LIB, else
// in $LD_LIBRARY_PATH or the system's library directories.
func findLib() (string, error) {
	const name = "libvirglrenderer.so.1"
	if p := os.Getenv("BACON_VIRGL_LIB"); p != "" {
		if _, err := os.Stat(p); err != nil {
			return "", fmt.Errorf("virgl: BACON_VIRGL_LIB: %w", err)
		}
		return p, nil
	}
	dirs := append(filepath.SplitList(os.Getenv("LD_LIBRARY_PATH")), libDirs...)
	for _, d := range dirs {
		if d == "" {
			continue
		}
		if p := filepath.Join(d, name); exists(p) {
			return p, nil
		}
	}
	return "", errors.New("virgl: " + name + " is not installed; " + howToInstall)
}

// findServer returns where virgl_render_server is: $RENDER_SERVER_EXEC_PATH,
// beside the library (as the helper looks), or where distributions put it.
func findServer(lib string) (string, error) {
	const name = "virgl_render_server"
	if p := os.Getenv("RENDER_SERVER_EXEC_PATH"); p != "" {
		if !exists(p) {
			return "", fmt.Errorf("virgl: RENDER_SERVER_EXEC_PATH: %s is missing", p)
		}
		return p, nil
	}
	dir := filepath.Dir(lib)
	l := []string{
		filepath.Join(dir, "..", "libexec", name), filepath.Join(dir, "..", "..", "libexec", name),
		"/usr/libexec/" + name, "/usr/local/libexec/" + name, "/usr/lib/" + name,
	}
	for _, p := range l {
		if exists(p) {
			return p, nil
		}
	}
	return "", errors.New("virgl: " + name + " is not installed (virglrenderer runs Venus in it); " + howToInstall)
}

// hasVulkanDriver reports whether the Vulkan loader would find a driver:
// one that the environment names, or an ICD in the loader's directories.
func hasVulkanDriver() bool {
	if os.Getenv("VK_DRIVER_FILES") != "" || os.Getenv("VK_ICD_FILENAMES") != "" {
		return true
	}
	dirs := []string{"/usr/share/vulkan/icd.d", "/usr/local/share/vulkan/icd.d", "/etc/vulkan/icd.d"}
	if h := os.Getenv("XDG_DATA_HOME"); h != "" {
		dirs = append(dirs, filepath.Join(h, "vulkan", "icd.d"))
	} else if h, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(h, ".local", "share", "vulkan", "icd.d"))
	}
	for _, d := range dirs {
		if l, _ := filepath.Glob(filepath.Join(d, "*.json")); len(l) > 0 {
			return true
		}
	}
	return false
}

func exists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}
