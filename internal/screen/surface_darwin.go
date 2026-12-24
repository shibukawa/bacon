//go:build darwin && arm64

package screen

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/shibukawa/bacon/internal/cfunc"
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
	if b.shadow != 0 {
		syscall.Munmap(b.mem)
		b.File.Close()
		b.shadow, b.mem, b.File = 0, nil, nil
	}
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

var (
	shmOpen   = cfunc.New("", "shm_open") // int shm_open(const char *, int, ...)
	shmUnlink = cfunc.New("", "shm_unlink")
)

// NewShmBuffer is NewBuffer for a screen whose frames the GPU draws: the
// memory is a POSIX shared memory object (File), which the render server
// maps too, and the IOSurface that viewers show is a copy of it, made at
// each Show. IOSurfaces cannot be handed to the render server, nor made of
// memory that exists already.
func NewShmBuffer(width, height, pitch uint32, size uint64) (*Buffer, error) {
	b, err := NewBuffer(width, height, pitch, size)
	if err != nil {
		return nil, err
	}
	name, err := syscall.BytePtrFromString(fmt.Sprintf("/bacon-%d-%d", os.Getpid(), b.id)) // 31 bytes at most
	if err != nil {
		b.Free()
		return nil, err
	}
	r, errno := shmOpen.CallVariadic(uintptr(unsafe.Pointer(name)), syscall.O_RDWR|syscall.O_CREAT|syscall.O_EXCL, 0o600)
	fd := int(int32(r))
	if fd < 0 {
		b.Free()
		return nil, fmt.Errorf("screen: shm_open: %w", errno)
	}
	shmUnlink.Call(uintptr(unsafe.Pointer(name))) // only the descriptors keep it
	f := os.NewFile(uintptr(fd), "shm")
	if err := f.Truncate(int64(b.Size)); err != nil {
		f.Close()
		b.Free()
		return nil, fmt.Errorf("screen: shm: %w", err)
	}
	mem, err := syscall.Mmap(fd, 0, int(b.Size), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		f.Close()
		b.Free()
		return nil, fmt.Errorf("screen: shm: mmap: %w", err)
	}
	b.shadow, b.Host, b.File, b.mem = b.Host, uintptr(unsafe.Pointer(&mem[0])), f, mem
	return b, nil
}

// publish copies the frame into the IOSurface that viewers show, for a
// buffer of NewShmBuffer.
func (b *Buffer) publish() {
	if b.shadow == 0 {
		return
	}
	n := min(uint64(b.Pitch)*uint64(b.Height), b.Size)
	copy(bytesAt(b.shadow, int(n)), b.mem[:n])
}

// bytesAt returns the n bytes at addr: memory that is not Go's.
func bytesAt(addr uintptr, n int) []byte {
	var p *byte
	*(*uintptr)(unsafe.Pointer(&p)) = addr
	return unsafe.Slice(p, n)
}

// NewBufferOf is for Linux: on macOS the GPU draws into IOSurfaces
// (NewShmBuffer).
func NewBufferOf(f *os.File, width, height, pitch uint32, size uint64) (*Buffer, error) {
	return nil, ErrUnsupported
}
