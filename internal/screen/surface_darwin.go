//go:build darwin && arm64

package screen

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Buffers are IOSurfaces, locked for as long as they live so that their
// memory stays where it is: bacon maps it into the guest. Viewers get them as
// Mach ports and show them with no copy.

const (
	cfPath  = "/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation"
	iosPath = "/System/Library/Frameworks/IOSurface.framework/IOSurface"
)

var (
	surfOnce sync.Once
	surfErr  error

	cfDictionaryCreateMutable func(alloc, capacity uintptr, keyCB, valueCB uintptr) uintptr
	cfDictionarySetValue      func(d, k, v uintptr)
	cfNumberCreate            func(alloc uintptr, typ int64, value unsafe.Pointer) uintptr
	cfRelease                 func(uintptr)
	cfRetain                  func(uintptr) uintptr

	ioSurfaceCreate         func(props uintptr) uintptr
	ioSurfaceLock           func(s uintptr, opts uint32, seed unsafe.Pointer) int32
	ioSurfaceUnlock         func(s uintptr, opts uint32, seed unsafe.Pointer) int32
	ioSurfaceBaseAddress    func(s uintptr) uintptr
	ioSurfaceAllocSize      func(s uintptr) uint64
	ioSurfaceBytesPerRow    func(s uintptr) uint64
	ioSurfaceCreateMachPort func(s uintptr) uint32
	ioSurfaceLookupPort     func(port uint32) uintptr
	ioSurfaceIsInUse        func(s uintptr) bool

	keyWidth, keyHeight, keyBytesPerElement, keyBytesPerRow, keyAllocSize, keyPixelFormat uintptr
	dictKeyCallBacks, dictValueCallBacks                                                  uintptr
)

func loadSurfaces() error {
	surfOnce.Do(func() {
		cf, err := purego.Dlopen(cfPath, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			surfErr = err
			return
		}
		ios, err := purego.Dlopen(iosPath, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			surfErr = err
			return
		}
		purego.RegisterLibFunc(&cfDictionaryCreateMutable, cf, "CFDictionaryCreateMutable")
		purego.RegisterLibFunc(&cfDictionarySetValue, cf, "CFDictionarySetValue")
		purego.RegisterLibFunc(&cfNumberCreate, cf, "CFNumberCreate")
		purego.RegisterLibFunc(&cfRelease, cf, "CFRelease")
		purego.RegisterLibFunc(&cfRetain, cf, "CFRetain")
		purego.RegisterLibFunc(&ioSurfaceCreate, ios, "IOSurfaceCreate")
		purego.RegisterLibFunc(&ioSurfaceLock, ios, "IOSurfaceLock")
		purego.RegisterLibFunc(&ioSurfaceUnlock, ios, "IOSurfaceUnlock")
		purego.RegisterLibFunc(&ioSurfaceBaseAddress, ios, "IOSurfaceGetBaseAddress")
		purego.RegisterLibFunc(&ioSurfaceAllocSize, ios, "IOSurfaceGetAllocSize")
		purego.RegisterLibFunc(&ioSurfaceBytesPerRow, ios, "IOSurfaceGetBytesPerRow")
		purego.RegisterLibFunc(&ioSurfaceCreateMachPort, ios, "IOSurfaceCreateMachPort")
		purego.RegisterLibFunc(&ioSurfaceLookupPort, ios, "IOSurfaceLookupFromMachPort")
		purego.RegisterLibFunc(&ioSurfaceIsInUse, ios, "IOSurfaceIsInUse")
		sym := func(lib uintptr, name string) uintptr {
			a, err := purego.Dlsym(lib, name)
			if err != nil {
				surfErr = err
				return 0
			}
			return a
		}
		global := func(lib uintptr, name string) uintptr { // a CFStringRef variable
			if a := sym(lib, name); a != 0 {
				p := *(*unsafe.Pointer)(unsafe.Pointer(&a)) // not Go memory
				return *(*uintptr)(p)
			}
			return 0
		}
		keyWidth = global(ios, "kIOSurfaceWidth")
		keyHeight = global(ios, "kIOSurfaceHeight")
		keyBytesPerElement = global(ios, "kIOSurfaceBytesPerElement")
		keyBytesPerRow = global(ios, "kIOSurfaceBytesPerRow")
		keyAllocSize = global(ios, "kIOSurfaceAllocSize")
		keyPixelFormat = global(ios, "kIOSurfacePixelFormat")
		dictKeyCallBacks = sym(cf, "kCFTypeDictionaryKeyCallBacks")
		dictValueCallBacks = sym(cf, "kCFTypeDictionaryValueCallBacks")
	})
	return surfErr
}

func cfNumber(v int64) uintptr {
	const sint64 = 4 // kCFNumberSInt64Type
	return cfNumberCreate(0, sint64, unsafe.Pointer(&v))
}

// NewBuffer makes a buffer of height rows of pitch bytes, at least size
// bytes long (rounded up to the host's pages). Rows hold width pixels of 4
// bytes, which viewers show as BGRA unless a frame says otherwise.
func NewBuffer(width, height, pitch uint32, size uint64) (*Buffer, error) {
	if err := loadSurfaces(); err != nil {
		return nil, err
	}
	hp := uint64(os.Getpagesize())
	size = (size + hp - 1) &^ (hp - 1)
	d := cfDictionaryCreateMutable(0, 0, dictKeyCallBacks, dictValueCallBacks)
	if d == 0 {
		return nil, errors.New("screen: CFDictionaryCreateMutable failed")
	}
	defer cfRelease(d)
	set := func(k uintptr, v int64) {
		n := cfNumber(v)
		cfDictionarySetValue(d, k, n)
		cfRelease(n)
	}
	set(keyWidth, int64(width))
	set(keyHeight, int64(height))
	set(keyBytesPerElement, 4)
	set(keyBytesPerRow, int64(pitch))
	set(keyAllocSize, int64(size))
	set(keyPixelFormat, 0x42475241) // 'BGRA'
	s := ioSurfaceCreate(d)
	if s == 0 {
		return nil, fmt.Errorf("screen: IOSurfaceCreate %dx%d (pitch %d) failed", width, height, pitch)
	}
	if r := ioSurfaceLock(s, 0, nil); r != 0 {
		cfRelease(s)
		return nil, fmt.Errorf("screen: IOSurfaceLock: %#x", r)
	}
	host, n := ioSurfaceBaseAddress(s), ioSurfaceAllocSize(s)
	if host%uintptr(hp) != 0 || n < size || uint64(ioSurfaceBytesPerRow(s)) != uint64(pitch) {
		ioSurfaceUnlock(s, 0, nil)
		cfRelease(s)
		return nil, fmt.Errorf("screen: IOSurface at %#x of %d bytes, rows of %d: not what was asked for", host, n, ioSurfaceBytesPerRow(s))
	}
	return &Buffer{Host: host, Size: size, Width: width, Height: height, Pitch: pitch, id: bufferID(), surf: s}, nil
}

// Free releases b: its memory goes once viewers have dropped it too.
func (b *Buffer) Free() {
	if b.surf == 0 {
		return
	}
	if b.port != 0 {
		deallocPort(b.port)
		b.port = 0
	}
	ioSurfaceUnlock(b.surf, 0, nil)
	cfRelease(b.surf)
	b.surf = 0
}

// machPort is the send right that viewers get the buffer by.
func (b *Buffer) machPort() uint32 {
	if b.port == 0 {
		b.port = ioSurfaceCreateMachPort(b.surf)
	}
	return b.port
}

// inUse reports that the window server may still be showing the buffer
// (its use count), after the viewers took the next frame.
func (b *Buffer) inUse() bool {
	return b.surf != 0 && ioSurfaceIsInUse != nil && ioSurfaceIsInUse(b.surf)
}

// lookUpSurface returns the IOSurface of a port received.
func lookUpSurface(port uint32) uintptr {
	if loadSurfaces() != nil {
		return 0
	}
	return ioSurfaceLookupPort(port)
}

// Release releases a surface of NewBuffer.
func Release(surface uintptr) {
	if surface != 0 {
		cfRelease(surface)
	}
}

// Memory returns where a surface of Added is in this process, and its size.
// It stays there until Release.
func Memory(surface uintptr) (uintptr, uint64) {
	const readOnly = 1 // kIOSurfaceLockReadOnly
	if ioSurfaceLock(surface, readOnly, nil) != 0 {
		return 0, 0
	}
	defer ioSurfaceUnlock(surface, readOnly, nil)
	return ioSurfaceBaseAddress(surface), ioSurfaceAllocSize(surface)
}

// ptrOf is an address that is not in Go's memory, as a pointer.
func ptrOf(a uintptr) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(&a)) }
