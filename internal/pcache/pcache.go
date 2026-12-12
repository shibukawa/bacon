//go:build windows

// Package pcache is a page cache shared by all tct processes (containers)
// of one image store: pages of image layer files, which never change, are
// kept once in a named shared memory section that every container's VM
// maps read-only into its guest physical address space.
//
// A page is identified by its content's place in the store: the layer and
// the byte range of the layer tar (Key). The section holds a header, one
// entry per data page, hash buckets and the data pages; a named mutex
// guards the metadata. Each process takes one of 64 slots; a page in use
// by a process has the slot's bit in its pins, and only unpinned pages are
// evicted (clock). Slots of processes that died are cleared by the others.
//
// Only one partition per process can map guest memory on WHP, so a process
// is one container; a process may still create several machines one after
// another (tests), which is why pins count references locally.
package pcache

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"math/bits"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// PageSize is the cache's page size.
const PageSize = 4096

// Key names the content of one page: N bytes (1..PageSize) at Off in layer
// Layer (the first 8 bytes of its diff ID); the rest of the page is zero.
type Key struct {
	Layer uint64
	Off   uint64
	N     uint32
}

const (
	magic    = 0x7463742d70636163 // "tct-pcac"
	maxSlots = 64

	// Header.
	hMagic   = 0
	hPages   = 8  // uint32
	hBuckets = 12 // uint32, power of two
	hEntOff  = 16 // uint64
	hBktOff  = 24
	hDataOff = 32
	hBump    = 40 // uint32: pages never used yet start here
	hFree    = 44 // uint32: free entry list (index+1)
	hHand    = 48 // uint32: clock hand
	hSlots   = 128
	slotSize = 16 // pid uint32, pad, creation time uint64

	// Entry, one per data page.
	eLayer = 0
	eOff   = 8
	ePins  = 16 // uint64 bitmap of slots
	eN     = 24 // uint32
	eNext  = 28 // uint32 chain (index+1)
	eState = 32 // uint32
	eRef   = 36 // uint32 clock bit
	entSz  = 40

	stFree    = 0
	stLoading = 1
	stValid   = 2
)

var (
	k32                  = syscall.NewLazyDLL("kernel32.dll")
	pCreateFileMapping   = k32.NewProc("CreateFileMappingW")
	pMapViewOfFile       = k32.NewProc("MapViewOfFile")
	pCreateMutex         = k32.NewProc("CreateMutexW")
	pReleaseMutex        = k32.NewProc("ReleaseMutex")
	pOpenProcess         = k32.NewProc("OpenProcess")
	pGetProcessTimes     = k32.NewProc("GetProcessTimes")
	pGetCurrentProcessID = k32.NewProc("GetCurrentProcessId")
)

// Cache is this process's view of the shared cache.
type Cache struct {
	base   unsafe.Pointer // the view
	size   uint64
	npages uint32
	data   unsafe.Pointer // first data page
	mutex  syscall.Handle
	slot   int

	mu    sync.Mutex
	refs  map[uint32]int // page -> references from this process's mappings
	byKey map[Key]uint32 // pages this process holds
	Stats Stats
}

// Stats counts lookups.
type Stats struct {
	Hits, Loads, Full atomic.Int64
}

var (
	defaultOnce  sync.Once
	defaultCache *Cache
)

// Default returns the process's cache for the store at root, or nil if it
// is disabled (TCT_PAGECACHE_MB=0) or unavailable. The first call decides.
func Default(root string) *Cache {
	defaultOnce.Do(func() {
		mb := 1024
		if v := os.Getenv("TCT_PAGECACHE_MB"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				mb = n
			}
		}
		if mb <= 0 {
			return
		}
		c, err := Open(root, uint64(mb)<<20)
		if err != nil {
			if os.Getenv("TCT_DEBUG") != "" {
				fmt.Fprintln(os.Stderr, "tct: shared page cache disabled:", err)
			}
			return
		}
		defaultCache = c
		if os.Getenv("TCT_DEBUG") != "" {
			p, f := c.Usage()
			fmt.Fprintf(os.Stderr, "tct: shared page cache %s: slot %d, %d pages filled, %d pinned\n", root, c.slot, f, p)
		}
	})
	return defaultCache
}

// Open attaches to (creating if needed) the cache of the store at root
// with room for size bytes of pages. A cache created by another process
// keeps its size.
func Open(root string, size uint64) (*Cache, error) {
	h := fnv.New64a()
	h.Write([]byte(root))
	name := fmt.Sprintf("Local\\tct-pcache-%016x", h.Sum64())
	npages := uint32(size / PageSize)
	if npages < 512 {
		return nil, errors.New("pcache: too small")
	}
	nbuckets := uint32(1) << bits.Len32(npages-1)
	entOff := uint64(PageSize)
	bktOff := entOff + uint64(npages)*entSz
	dataOff := (bktOff + uint64(nbuckets)*4 + 2<<20 - 1) &^ (2<<20 - 1)
	total := dataOff + uint64(npages)*PageSize

	mname, _ := syscall.UTF16PtrFromString(name + "-lock")
	mh, _, err := pCreateMutex.Call(0, 0, uintptr(unsafe.Pointer(mname)))
	if mh == 0 {
		return nil, fmt.Errorf("pcache: CreateMutex: %w", err)
	}
	c := &Cache{mutex: syscall.Handle(mh), slot: -1, refs: map[uint32]int{}, byKey: map[Key]uint32{}}
	c.lock()
	defer c.unlock()
	sname, _ := syscall.UTF16PtrFromString(name)
	const pageReadWrite = 0x04
	sh, _, err := pCreateFileMapping.Call(uintptr(syscall.InvalidHandle), 0, pageReadWrite,
		uintptr(total>>32), uintptr(total&0xFFFFFFFF), uintptr(unsafe.Pointer(sname)))
	if sh == 0 {
		syscall.CloseHandle(c.mutex)
		return nil, fmt.Errorf("pcache: CreateFileMapping: %w", err)
	}
	const fileMapAllAccess = 0xF001F
	v, _, err := pMapViewOfFile.Call(sh, fileMapAllAccess, 0, 0, 0)
	if v == 0 {
		syscall.CloseHandle(syscall.Handle(sh))
		syscall.CloseHandle(c.mutex)
		return nil, fmt.Errorf("pcache: MapViewOfFile: %w", err)
	}
	c.base = *(*unsafe.Pointer)(unsafe.Pointer(&v))
	if c.u64(hMagic) != magic {
		// First user (with the lock held): lay it out.
		*c.p32(hPages) = npages
		*c.p32(hBuckets) = nbuckets
		*c.p64(hEntOff) = entOff
		*c.p64(hBktOff) = bktOff
		*c.p64(hDataOff) = dataOff
		*c.p32(hBump) = 0
		*c.p32(hFree) = 0
		*c.p64(hMagic) = magic
	}
	c.npages = c.u32(hPages)
	c.data = unsafe.Add(c.base, c.u64(hDataOff))
	c.size = uint64(c.npages) * PageSize
	if err := c.takeSlot(); err != nil {
		return nil, err
	}
	return c, nil
}

// lock takes the cross-process mutex. A Windows mutex belongs to the thread
// that took it, and only that thread can release it, so the goroutine stays
// on its thread until unlock: released from another thread, the mutex would
// stay taken and block every process using the cache.
func (c *Cache) lock() {
	runtime.LockOSThread()
	syscall.WaitForSingleObject(c.mutex, syscall.INFINITE) // also WAIT_ABANDONED: ours now
}

func (c *Cache) unlock() {
	pReleaseMutex.Call(uintptr(c.mutex))
	runtime.UnlockOSThread()
}

func (c *Cache) p32(off uint64) *uint32 { return (*uint32)(unsafe.Add(c.base, off)) }
func (c *Cache) p64(off uint64) *uint64 { return (*uint64)(unsafe.Add(c.base, off)) }
func (c *Cache) u32(off uint64) uint32  { return *c.p32(off) }
func (c *Cache) u64(off uint64) uint64  { return *c.p64(off) }

func (c *Cache) ent(i uint32) uint64 { return c.u64(hEntOff) + uint64(i)*entSz }
func (c *Cache) bucket(k Key) uint64 {
	var b [20]byte
	binary.LittleEndian.PutUint64(b[0:], k.Layer)
	binary.LittleEndian.PutUint64(b[8:], k.Off)
	binary.LittleEndian.PutUint32(b[16:], k.N)
	h := fnv.New32a()
	h.Write(b[:])
	return c.u64(hBktOff) + uint64(h.Sum32()&(c.u32(hBuckets)-1))*4
}

func (c *Cache) keyOf(i uint32) Key {
	e := c.ent(i)
	return Key{c.u64(e + eLayer), c.u64(e + eOff), c.u32(e + eN)}
}

// processAlive reports whether pid is still the process that created slot
// (same creation time).
func processAlive(pid uint32, created uint64) bool {
	const queryLimited = 0x1000
	h, _, _ := pOpenProcess.Call(queryLimited|syscall.SYNCHRONIZE, 0, uintptr(pid))
	if h == 0 {
		return false
	}
	defer syscall.CloseHandle(syscall.Handle(h))
	if ev, _ := syscall.WaitForSingleObject(syscall.Handle(h), 0); ev == syscall.WAIT_OBJECT_0 {
		return false
	}
	return processCreated(uintptr(h)) == created
}

func processCreated(h uintptr) uint64 {
	var ct, et, kt, ut syscall.Filetime
	pGetProcessTimes.Call(h, uintptr(unsafe.Pointer(&ct)), uintptr(unsafe.Pointer(&et)), uintptr(unsafe.Pointer(&kt)), uintptr(unsafe.Pointer(&ut)))
	return uint64(ct.HighDateTime)<<32 | uint64(ct.LowDateTime)
}

// takeSlot claims a process slot, clearing those of dead processes. Called
// with the lock held.
func (c *Cache) takeSlot() error {
	c.reapSlots()
	pid, _, _ := pGetCurrentProcessID.Call()
	self, _ := syscall.GetCurrentProcess()
	for i := 0; i < maxSlots; i++ {
		s := uint64(hSlots + i*slotSize)
		if c.u32(s) == 0 {
			*c.p32(s) = uint32(pid)
			*c.p64(s + 8) = processCreated(uintptr(self))
			c.slot = i
			return nil
		}
	}
	return errors.New("pcache: no free process slot")
}

// reapSlots frees the slots (and pins) of processes that are gone. Called
// with the lock held.
func (c *Cache) reapSlots() {
	var dead uint64
	for i := 0; i < maxSlots; i++ {
		s := uint64(hSlots + i*slotSize)
		if pid := c.u32(s); pid != 0 && i != c.slot && !processAlive(pid, c.u64(s+8)) {
			dead |= 1 << i
			*c.p32(s) = 0
			*c.p64(s + 8) = 0
		}
	}
	if dead == 0 {
		return
	}
	n := c.u32(hBump)
	for i := uint32(0); i < n; i++ {
		*c.p64(c.ent(i) + ePins) &^= dead
	}
}

// Page returns the host address of data page i.
func (c *Cache) Page(i uint32) []byte {
	return unsafe.Slice((*byte)(unsafe.Add(c.data, uintptr(i)*PageSize)), PageSize)
}

// DataHost returns the host address and size of the data pages.
func (c *Cache) DataHost() (uintptr, uint64) { return uintptr(c.data), c.size }

// Get returns the page holding k, loading it with load (into a zeroed
// page) if no process has it yet, with one reference for the caller
// (Unref). It fails if every page is in use, or another process is loading
// the page right now.
//
// The process's pin of a page changes only with c.mu held, so that a last
// Unref cannot drop the pin a concurrent Get relies on.
func (c *Cache) Get(k Key, load func([]byte)) (uint32, bool) {
	if k.N == 0 || k.N > PageSize {
		return 0, false
	}
	return c.get(k, load, 0)
}

func (c *Cache) get(k Key, load func([]byte), attempt int) (uint32, bool) {
	c.mu.Lock()
	if i, ok := c.byKey[k]; ok {
		c.refs[i]++
		c.mu.Unlock()
		c.Stats.Hits.Add(1)
		return i, true
	}
	c.lock()
	bkt := c.bucket(k)
	var found uint32
	for j := c.u32(bkt); j != 0; j = c.u32(c.ent(j-1) + eNext) {
		if c.keyOf(j-1) == k {
			found = j
			break
		}
	}
	if found != 0 {
		i := found - 1
		e := c.ent(i)
		if c.u32(e+eState) != stValid {
			c.unlock()
			c.mu.Unlock()
			// Another process is reading it in: wait a little for it.
			if attempt < 200 {
				runtime.Gosched()
				time.Sleep(10 * time.Microsecond)
				return c.get(k, load, attempt+1)
			}
			return 0, false
		}
		*c.p64(e + ePins) |= 1 << c.slot
		*c.p32(e + eRef) = 1
		c.unlock()
		c.byKey[k] = i
		c.refs[i]++
		c.mu.Unlock()
		c.Stats.Hits.Add(1)
		return i, true
	}
	i, ok := c.alloc()
	if !ok {
		c.unlock()
		c.mu.Unlock()
		c.Stats.Full.Add(1)
		return 0, false
	}
	e := c.ent(i)
	*c.p64(e + eLayer) = k.Layer
	*c.p64(e + eOff) = k.Off
	*c.p32(e + eN) = k.N
	*c.p64(e + ePins) = 1 << c.slot
	*c.p32(e + eRef) = 1
	*c.p32(e + eState) = stLoading
	*c.p32(e + eNext) = c.u32(bkt)
	*c.p32(bkt) = i + 1
	c.unlock()
	c.mu.Unlock()

	// Others (also our other threads) skip the page until it is valid.
	p := c.Page(i)
	clear(p)
	load(p[:k.N])
	atomic.StoreUint32(c.p32(e+eState), stValid)
	c.Stats.Loads.Add(1)
	c.mu.Lock()
	c.byKey[k] = i
	c.refs[i]++
	c.mu.Unlock()
	return i, true
}

// Ref adds a reference to page i (fork).
func (c *Cache) Ref(i uint32) {
	c.mu.Lock()
	c.refs[i]++
	c.mu.Unlock()
}

// Unref drops a reference; the page is unpinned with the last one.
func (c *Cache) Unref(i uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refs[i]--
	if c.refs[i] > 0 {
		return
	}
	delete(c.refs, i)
	delete(c.byKey, c.keyOf(i))
	c.lock()
	*c.p64(c.ent(i) + ePins) &^= 1 << c.slot
	c.unlock()
}

// Refs returns this process's references to page i.
func (c *Cache) Refs(i uint32) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.refs[i]
}

// alloc takes a never used page, a freed one, or evicts an unpinned page.
// Called with the lock held.
func (c *Cache) alloc() (uint32, bool) {
	if f := c.u32(hFree); f != 0 {
		*c.p32(hFree) = c.u32(c.ent(f-1) + eNext)
		return f - 1, true
	}
	if b := c.u32(hBump); b < c.npages {
		*c.p32(hBump) = b + 1
		return b, true
	}
	for pass := 0; pass < 2; pass++ {
		if i, ok := c.evict(); ok {
			return i, true
		}
		c.reapSlots() // pins of dead processes may hold everything
	}
	return 0, false
}

// evict runs the clock over the pages: unpinned pages lose their reference
// bit and then their place. Called with the lock held.
func (c *Cache) evict() (uint32, bool) {
	n := c.npages
	hand := c.u32(hHand)
	for step := uint32(0); step < 2*n; step++ {
		i := hand
		hand = (hand + 1) % n
		e := c.ent(i)
		if c.u32(e+eState) != stValid || c.u64(e+ePins) != 0 {
			continue
		}
		if c.u32(e+eRef) != 0 {
			*c.p32(e + eRef) = 0
			continue
		}
		// Unlink from its bucket.
		k := c.keyOf(i)
		p := c.bucket(k)
		for j := c.u32(p); j != 0; j = c.u32(p) {
			if j-1 == i {
				*c.p32(p) = c.u32(e + eNext)
				break
			}
			p = c.ent(j-1) + eNext
		}
		*c.p32(e + eState) = stFree
		*c.p32(hHand) = hand
		return i, true
	}
	*c.p32(hHand) = hand
	return 0, false
}

// Release drops every reference of this process and gives up its slot.
func (c *Cache) Release() {
	c.mu.Lock()
	refs := c.refs
	c.refs, c.byKey = map[uint32]int{}, map[Key]uint32{}
	c.mu.Unlock()
	c.lock()
	defer c.unlock()
	for i := range refs {
		*c.p64(c.ent(i) + ePins) &^= 1 << c.slot
	}
}

// Usage returns the pages in use by any process and the pages ever filled.
func (c *Cache) Usage() (pinned, filled int) {
	c.lock()
	defer c.unlock()
	n := c.u32(hBump)
	for i := uint32(0); i < n; i++ {
		e := c.ent(i)
		if c.u32(e+eState) == stValid {
			filled++
			if c.u64(e+ePins) != 0 {
				pinned++
			}
		}
	}
	return
}

// Held returns this process's references, by page (container checkpoint).
func (c *Cache) Held() map[uint32]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[uint32]int, len(c.refs))
	for i, n := range c.refs {
		out[i] = n
	}
	return out
}

// KeyOf returns the key page i holds.
func (c *Cache) KeyOf(i uint32) Key {
	c.lock()
	defer c.unlock()
	return c.keyOf(i)
}
