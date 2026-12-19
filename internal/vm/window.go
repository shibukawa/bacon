package vm

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"
)

const (
	pageSize    = 4096
	windowAlign = 64 << 10
)

// Window is host memory, outside guest RAM, that the guest can map: memory
// shared with the GPU driver. Its pages have guest physical addresses above
// RAM and are reference counted as a whole.
type Window struct {
	PA, Size uint64
	Host     uintptr
	file     *os.File // what Host maps, from fileOff on, for stub processes to map; or nil
	fileOff  int64
	scratch  uintptr // what replaced the host's memory (DetachWindow), or 0
	span     uint64  // reserved guest physical size
	live     atomic.Int64
	free     func()
	revoked  bool // guarded by winTable.mu
}

type winTable struct {
	mu    sync.RWMutex
	list  []*Window
	spare map[uint64][]uint64 // released ranges by span
	next  uint64
	top   uint64
	mapFn func(host uintptr, gpa, size uint64, flags uint32) error
	unmap func(gpa, size uint64) error
}

// setWindowHooks puts the windows above RAM and the shared pages (so call
// attachShared first) and below top.
func (m *PhysMem) setWindowHooks(mapFn func(uintptr, uint64, uint64, uint32) error, unmap func(uint64, uint64) error, top uint64) {
	m.windows.mapFn, m.windows.unmap, m.windows.top = mapFn, unmap, top
	m.windows.next = m.aboveRAM()
	m.windows.spare = map[uint64][]uint64{}
}

// HasWindows reports whether the guest can get windows: not with the stub
// processes of Windows and macOS.
func (m *PhysMem) HasWindows() bool { return m.windows.mapFn != nil }

// AddWindow maps size bytes of page-aligned host memory into the guest
// physical address space. It starts with one reference per page plus one for
// the caller (dropped with PutWindow); free runs when the last one goes.
func (m *PhysMem) AddWindow(host uintptr, size uint64, writable bool, free func()) (*Window, error) {
	return m.AddFileWindow(nil, 0, host, size, writable, free)
}

// AddFileWindow is AddWindow for memory that maps f from off on. Without a
// hypervisor on Linux, stub processes map f too (sestub_linux.go); f nil
// is memory that they cannot have. f must stay open until free runs.
func (m *PhysMem) AddFileWindow(f *os.File, off int64, host uintptr, size uint64, writable bool, free func()) (*Window, error) {
	t := &m.windows
	if t.mapFn == nil || host%pageSize != 0 || size == 0 || size%pageSize != 0 {
		return nil, errors.New("vm: bad host window")
	}
	span := (size + windowAlign - 1) &^ (windowAlign - 1)
	flags := uint32(mapRead)
	if writable {
		flags |= mapWrite
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var pa uint64
	if s := t.spare[span]; len(s) > 0 {
		pa, t.spare[span] = s[len(s)-1], s[:len(s)-1]
	} else {
		if t.next+span > t.top {
			return nil, ErrNoMem
		}
		pa = t.next
		t.next += span
	}
	if err := t.mapFn(host, pa, size, flags); err != nil {
		t.spare[span] = append(t.spare[span], pa)
		return nil, err
	}
	w := &Window{PA: pa, Size: size, Host: host, file: f, fileOff: off, span: span, free: free}
	w.live.Store(int64(size/pageSize) + 1)
	t.list = append(t.list, w)
	return w, nil
}

// RevokeWindow removes the guest's access at once, for host memory that is
// about to disappear.
func (m *PhysMem) RevokeWindow(w *Window) {
	m.windows.mu.Lock()
	defer m.windows.mu.Unlock()
	if !w.revoked {
		w.revoked = true
		m.windows.unmap(w.PA, w.Size)
	}
}

// DetachWindow takes the host's memory out of a window, at once, for memory
// that is about to disappear while the guest may still have it mapped. The
// guest, and this process for it, then have zeroed memory there. A window that
// is gone already is left alone.
func (m *PhysMem) DetachWindow(w *Window) {
	t := &m.windows
	t.mu.Lock()
	defer t.mu.Unlock()
	if w.revoked || w.scratch != 0 || !slices.Contains(t.list, w) {
		return
	}
	h, err := AllocHost(w.Size)
	// A vCPU that touches the window from here on leaves the guest, and
	// tries again (detached).
	t.unmap(w.PA, w.Size)
	if err == nil {
		w.scratch = h
		atomic.StoreUintptr(&w.Host, h)
		err = t.mapFn(h, w.PA, w.Size, mapRead|mapWrite)
	}
	if err != nil {
		w.revoked = true // a guest that still uses it stops there
	}
}

// detached reports whether pa is in a window that DetachWindow gave other
// memory, waiting for it to be done: an access that failed will now succeed.
func (m *PhysMem) detached(pa uint64) bool {
	m.windows.mu.RLock()
	defer m.windows.mu.RUnlock()
	for _, w := range m.windows.list {
		if pa >= w.PA && pa < w.PA+w.Size {
			return w.scratch != 0 && !w.revoked
		}
	}
	return false
}

// HoldWindow adds a reference.
func (m *PhysMem) HoldWindow(w *Window) { w.live.Add(1) }

// PutWindow drops a reference.
func (m *PhysMem) PutWindow(w *Window) {
	n := w.live.Add(-1)
	if n < 0 {
		panic(fmt.Sprintf("vm: double free of window %#x", w.PA))
	}
	if n > 0 {
		return
	}
	m.RevokeWindow(w)
	t := &m.windows
	t.mu.Lock()
	for i, x := range t.list {
		if x == w {
			t.list = append(t.list[:i], t.list[i+1:]...)
			break
		}
	}
	t.spare[w.span] = append(t.spare[w.span], w.PA)
	t.mu.Unlock()
	if w.free != nil {
		w.free()
	}
	if w.scratch != 0 {
		FreeHost(w.scratch)
	}
}

// window returns the window containing pa, or nil if pa is guest RAM.
func (m *PhysMem) window(pa uint64) *Window {
	if pa < m.Base+m.Size {
		return nil
	}
	return m.WindowAt(pa)
}

// WindowAt returns the window containing pa, if any.
func (m *PhysMem) WindowAt(pa uint64) *Window {
	m.windows.mu.RLock()
	defer m.windows.mu.RUnlock()
	for _, w := range m.windows.list {
		if pa >= w.PA && pa < w.PA+w.Size {
			return w
		}
	}
	return nil
}

func (w *Window) bytes(pa uint64, n int) []byte {
	if pa+uint64(n) > w.PA+w.Size {
		panic(fmt.Sprintf("vm: PA %#x+%d out of window", pa, n))
	}
	h := atomic.LoadUintptr(&w.Host) + uintptr(pa-w.PA)
	return unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&h))), n)
}
