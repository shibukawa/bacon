package screen

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Buffers are sections (pagefile-backed file mappings): bacon maps a view
// into the guest, and each viewer gets a handle of its own, duplicated into
// its process, that it maps read-only.

// NewBuffer makes a buffer of height rows of pitch bytes, at least size
// bytes long (rounded up to the host's pages).
func NewBuffer(width, height, pitch uint32, size uint64) (*Buffer, error) {
	hp := uint64(os.Getpagesize())
	size = (size + hp - 1) &^ (hp - 1)
	sec, err := windows.CreateFileMapping(windows.InvalidHandle, nil, windows.PAGE_READWRITE, uint32(size>>32), uint32(size), nil)
	if err != nil {
		return nil, fmt.Errorf("screen: CreateFileMapping of %d bytes: %w", size, err)
	}
	host, err := windows.MapViewOfFile(sec, windows.FILE_MAP_READ|windows.FILE_MAP_WRITE, 0, 0, uintptr(size))
	if err != nil {
		windows.CloseHandle(sec)
		return nil, fmt.Errorf("screen: MapViewOfFile of %d bytes: %w", size, err)
	}
	return &Buffer{Host: host, Size: size, Width: width, Height: height, Pitch: pitch, id: bufferID(), section: uintptr(sec)}, nil
}

// Free unmaps the buffer and closes its section: the memory goes once the
// viewers have dropped their views too.
func (b *Buffer) Free() {
	if b.gpu != nil {
		b.gpu.free()
		b.gpu = nil
		return
	}
	if b.section == 0 {
		return
	}
	windows.UnmapViewOfFile(b.Host)
	windows.CloseHandle(windows.Handle(b.section))
	b.section = 0
}

// inUse: nothing shows the buffer but the viewers, which copy it.
func (b *Buffer) inUse() bool { return false }

// NewShmBuffer is NewBuffer: a section is memory that others can map.
func NewShmBuffer(width, height, pitch uint32, size uint64) (*Buffer, error) {
	return NewBuffer(width, height, pitch, size)
}

func (b *Buffer) publish() {}

// Release unmaps a surface of Added (a view of the buffer's section).
func Release(surface uintptr) {
	if surface != 0 {
		windows.UnmapViewOfFile(surface)
	}
}

// Memory returns where a surface of Added is in this process, and its size.
// It stays there until Release.
func Memory(surface uintptr) (uintptr, uint64) {
	if surface == 0 {
		return 0, 0
	}
	var mi windows.MemoryBasicInformation
	if windows.VirtualQuery(surface, &mi, unsafe.Sizeof(mi)) != nil {
		return 0, 0
	}
	return surface, uint64(mi.RegionSize)
}
