package vfs

/*
#cgo LDFLAGS: -framework CoreServices
#include <CoreServices/CoreServices.h>
#include <stdlib.h>
#include <sys/param.h>

FSEventStreamRef tct_watch_start(const char *path, uintptr_t ctx, double latency, void **queue);
void tct_watch_stop(FSEventStreamRef st, void *queue);
int tct_getpath(const char *path, char *out);
*/
import "C"

import (
	"errors"
	"os"
	"path/filepath"
	"runtime/cgo"
	"strings"
	"sync"
	"unsafe"
)

// HostWatchSupported reports whether WatchHost works on this OS.
const HostWatchSupported = true

// fsWatch receives the FSEvents of one bind mount (fsevents_darwin.c).
type fsWatch struct {
	s      *hostSync
	prefix string // the root as FSEvents reports it, with a trailing slash

	mu      sync.Mutex // serializes the initial scan and the callbacks
	batch   []string
	seen    map[string]bool
	rescan  bool
	stopped bool
}

// Flags of FSEvents that mean that events were lost or the root changed.
const fsRescan = C.kFSEventStreamEventFlagMustScanSubDirs | C.kFSEventStreamEventFlagUserDropped |
	C.kFSEventStreamEventFlagKernelDropped | C.kFSEventStreamEventFlagRootChanged

// WatchHost keeps the bind mount root (from NewHostDir) in step with changes
// by host programs and reports them to notify. If only is not empty, just
// this file in root is watched. Nothing is reported after stop returned.
func WatchHost(root *Inode, only string, notify HostNotify) (stop func(), err error) {
	dir, err := canonicalPath(root.Host)
	if err != nil {
		return nil, &os.PathError{Op: "watch", Path: root.Host, Err: err}
	}
	w := &fsWatch{s: &hostSync{root: root, only: only, notify: notify}, prefix: strings.TrimSuffix(dir, "/") + "/", seen: map[string]bool{}}
	h := cgo.NewHandle(w)
	cdir := C.CString(dir)
	defer C.free(unsafe.Pointer(cdir))
	var q unsafe.Pointer
	st := C.tct_watch_start(cdir, C.uintptr_t(h), 0.02, &q)
	if st == nil {
		h.Delete()
		return nil, &os.PathError{Op: "watch", Path: root.Host, Err: errors.New("cannot start an FSEvents stream")}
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
		C.tct_watch_stop(st, q)
		<-done
		h.Delete()
	}, nil
}

// canonicalPath returns dir as FSEvents reports paths below it.
func canonicalPath(dir string) (string, error) {
	c := C.CString(dir)
	defer C.free(unsafe.Pointer(c))
	var buf [C.MAXPATHLEN]C.char
	if C.tct_getpath(c, &buf[0]) != 0 {
		return filepath.EvalSymlinks(dir)
	}
	return C.GoString(&buf[0]), nil
}

//export tctHostEvent
func tctHostEvent(h C.uintptr_t, path *C.char, flags C.uint) {
	w := cgo.Handle(h).Value().(*fsWatch)
	w.mu.Lock()
	defer w.mu.Unlock()
	if flags&fsRescan != 0 {
		w.rescan = true
		return
	}
	p := C.GoString(path)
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

//export tctHostEventsDone
func tctHostEventsDone(h C.uintptr_t) {
	w := cgo.Handle(h).Value().(*fsWatch)
	w.mu.Lock()
	defer w.mu.Unlock()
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
