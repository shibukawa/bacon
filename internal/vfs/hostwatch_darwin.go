package vfs

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/shibukawa/bacon/internal/cfunc"
)

// HostWatchSupported reports whether WatchHost works on this OS.
const HostWatchSupported = true

// fsWatch receives the FSEvents of one bind mount.
type fsWatch struct {
	s      *hostSync
	prefix string // the root as FSEvents reports it, with a trailing slash

	mu      sync.Mutex // serializes the initial scan and the callbacks
	batch   []string
	seen    map[string]bool
	rescan  bool
	stopped bool
}

// Flags of FSEvents (FSEvents.h).
const (
	fsMustScanSubDirs = 0x1
	fsUserDropped     = 0x2
	fsKernelDropped   = 0x4
	fsRootChanged     = 0x20

	// Those that mean that events were lost or the root changed.
	fsRescan = fsMustScanSubDirs | fsUserDropped | fsKernelDropped | fsRootChanged

	fsCreateNoDefer    = 0x2
	fsCreateWatchRoot  = 0x4
	fsCreateFileEvents = 0x10

	fsSinceNow = ^uint64(0) // kFSEventStreamEventIdSinceNow
)

const cfStringUTF8 = 0x08000100 // kCFStringEncodingUTF8

// fsContext is FSEventStreamContext.
type fsContext struct {
	version                          int
	info                             uintptr
	retain, release, copyDescription uintptr
}

// fsAPI is the part of macOS that a watch needs. Pointers to objects are
// uintptr: they are not Go memory.
type fsAPI struct {
	cfRelease      func(obj uintptr)
	stringCreate   func(alloc uintptr, s string, encoding uint32) uintptr
	arrayCreate    func(alloc uintptr, values *uintptr, n int, callbacks uintptr) uintptr
	arrayCallbacks uintptr // &kCFTypeArrayCallBacks

	create     func(alloc, callback uintptr, ctx *fsContext, paths uintptr, since uint64, latency float64, flags uint32) uintptr
	setQueue   func(stream, queue uintptr)
	start      func(stream uintptr) bool
	stop       func(stream uintptr)
	invalidate func(stream uintptr)
	release    func(stream uintptr)

	queueCreate  func(label string, attr uintptr) uintptr
	queueRelease func(queue uintptr)
	queueSync    func(queue, arg, f uintptr)

	callback uintptr // fsCallback as a C function; never freed, so there is one
	noop     uintptr // a C function that does nothing with a NULL argument
}

// loadFSAPI loads CoreServices, which takes a while, at the first watch.
var loadFSAPI = sync.OnceValues(func() (*fsAPI, error) {
	const frameworks = "/System/Library/Frameworks/"
	cf, err := purego.Dlopen(frameworks+"CoreFoundation.framework/CoreFoundation", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, err
	}
	cs, err := purego.Dlopen(frameworks+"CoreServices.framework/CoreServices", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, err
	}
	a := &fsAPI{}
	if a.arrayCallbacks, err = purego.Dlsym(cf, "kCFTypeArrayCallBacks"); err != nil {
		return nil, err
	}
	for _, f := range []struct {
		ptr  any
		lib  uintptr
		name string
	}{
		{&a.cfRelease, cf, "CFRelease"},
		{&a.stringCreate, cf, "CFStringCreateWithCString"},
		{&a.arrayCreate, cf, "CFArrayCreate"},
		{&a.create, cs, "FSEventStreamCreate"},
		{&a.setQueue, cs, "FSEventStreamSetDispatchQueue"},
		{&a.start, cs, "FSEventStreamStart"},
		{&a.stop, cs, "FSEventStreamStop"},
		{&a.invalidate, cs, "FSEventStreamInvalidate"},
		{&a.release, cs, "FSEventStreamRelease"},
		{&a.queueCreate, purego.RTLD_DEFAULT, "dispatch_queue_create"},
		{&a.queueRelease, purego.RTLD_DEFAULT, "dispatch_release"},
		{&a.queueSync, purego.RTLD_DEFAULT, "dispatch_sync_f"},
	} {
		sym, err := purego.Dlsym(f.lib, f.name)
		if err != nil {
			return nil, err
		}
		purego.RegisterFunc(f.ptr, sym)
	}
	if a.noop, err = cfunc.New("", "free").Find(); err != nil {
		return nil, err
	}
	a.callback = purego.NewCallback(fsCallback)
	return a, nil
})

// watch starts a stream for dir whose events go to the fsWatch with the key
// id. No callback runs after stop returned.
func (a *fsAPI) watch(dir string, id uintptr) (stop func(), err error) {
	const serial = 0 // DISPATCH_QUEUE_SERIAL
	path := a.stringCreate(0, dir, cfStringUTF8)
	if path == 0 {
		return nil, errors.New("the path is not valid UTF-8")
	}
	defer a.cfRelease(path)
	paths := a.arrayCreate(0, &path, 1, a.arrayCallbacks)
	defer a.cfRelease(paths)
	st := a.create(0, a.callback, &fsContext{info: id}, paths, fsSinceNow, 0.02,
		fsCreateFileEvents|fsCreateNoDefer|fsCreateWatchRoot)
	if st == 0 {
		return nil, errors.New("cannot create an FSEvents stream")
	}
	q := a.queueCreate("bacon.hostwatch", serial)
	a.setQueue(st, q)
	if !a.start(st) {
		a.invalidate(st)
		a.release(st)
		a.queueRelease(q)
		return nil, errors.New("cannot start an FSEvents stream")
	}
	return func() {
		a.stop(st)
		a.invalidate(st)
		a.release(st)
		a.queueSync(q, 0, a.noop) // wait for a callback in progress
		a.queueRelease(q)
	}, nil
}

// fsWatches finds the fsWatch of a callback: C only gets a number.
var fsWatches struct {
	sync.Mutex
	last uintptr
	m    map[uintptr]*fsWatch
}

func addWatch(w *fsWatch) uintptr {
	fsWatches.Lock()
	defer fsWatches.Unlock()
	if fsWatches.m == nil {
		fsWatches.m = map[uintptr]*fsWatch{}
	}
	fsWatches.last++
	fsWatches.m[fsWatches.last] = w
	return fsWatches.last
}

func removeWatch(id uintptr) {
	fsWatches.Lock()
	defer fsWatches.Unlock()
	delete(fsWatches.m, id)
}

// fsCallback is the FSEventStreamCallback of all streams. It runs on the
// stream's dispatch queue, one batch at a time.
func fsCallback(stream, id, n uintptr, paths, flags unsafe.Pointer, ids uintptr) {
	fsWatches.Lock()
	w := fsWatches.m[id]
	fsWatches.Unlock()
	if w == nil || n == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	fl := unsafe.Slice((*uint32)(flags), n)
	for i, p := range unsafe.Slice((**byte)(paths), n) {
		w.event(cString(p), fl[i])
	}
	w.done()
}

// cString copies a NUL-terminated string.
func cString(p *byte) string {
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return string(unsafe.Slice(p, n))
}

// WatchHost keeps the bind mount root (from NewHostDir) in step with changes
// by host programs and reports them to notify. If only is not empty, just
// this file in root is watched. Nothing is reported after stop returned.
func WatchHost(root *Inode, only string, notify HostNotify) (stop func(), err error) {
	dir, err := canonicalPath(root.Host)
	if err != nil {
		return nil, &os.PathError{Op: "watch", Path: root.Host, Err: err}
	}
	w := &fsWatch{s: &hostSync{root: root, only: only, notify: notify}, prefix: strings.TrimSuffix(dir, "/") + "/", seen: map[string]bool{}}
	api, err := loadFSAPI()
	if err != nil {
		return nil, &os.PathError{Op: "watch", Path: root.Host, Err: err}
	}
	id := addWatch(w)
	stopStream, err := api.watch(dir, id)
	if err != nil {
		removeWatch(id)
		return nil, &os.PathError{Op: "watch", Path: root.Host, Err: err}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.mu.Lock()
		defer w.mu.Unlock()
		if !w.stopped {
			w.s.all() // a tree from a checkpoint may be out of date
		}
	}()
	return func() {
		w.mu.Lock()
		w.stopped = true
		w.mu.Unlock()
		stopStream()
		<-done
		removeWatch(id)
	}, nil
}

var fcntl = cfunc.New("", "fcntl")

// canonicalPath returns dir as FSEvents reports paths below it: as the file
// system stores it (symbolic links resolved, the case of the names on disk).
func canonicalPath(dir string) (string, error) {
	const (
		getPath    = 50   // F_GETPATH
		maxPathLen = 1024 // MAXPATHLEN
	)
	if fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0); err == nil {
		defer syscall.Close(fd)
		buf := make([]byte, maxPathLen)
		if r, _ := fcntl.CallVariadic(uintptr(fd), getPath, uintptr(unsafe.Pointer(&buf[0]))); int32(r) != -1 {
			p, _, _ := bytes.Cut(buf, []byte{0})
			return string(p), nil
		}
	}
	return filepath.EvalSymlinks(dir)
}

// event adds one event to the batch. Called with w.mu held.
func (w *fsWatch) event(p string, flags uint32) {
	if flags&fsRescan != 0 {
		w.rescan = true
		return
	}
	// The file system decides the case of names, so compare the root without.
	if len(p) <= len(w.prefix) || !strings.EqualFold(p[:len(w.prefix)], w.prefix) {
		return // the root itself, or outside
	}
	rel := p[len(w.prefix):]
	if !w.seen[rel] {
		w.seen[rel] = true
		w.batch = append(w.batch, rel)
	}
}

// done handles the complete batch. Called with w.mu held.
func (w *fsWatch) done() {
	batch, rescan := w.batch, w.rescan
	w.batch, w.rescan = nil, false
	clear(w.seen)
	if w.stopped {
		return
	}
	if rescan {
		w.s.all()
		return
	}
	for _, rel := range batch {
		if w.s.only == "" || rel == w.s.only {
			w.s.path(rel)
		}
	}
}
