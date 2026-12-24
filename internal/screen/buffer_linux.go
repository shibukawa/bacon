package screen

import (
	"os"

	"golang.org/x/sys/unix"
)

// Buffers are memfds, mapped shared: stub processes (no KVM) map the same
// file, and a viewer could have it too.

// NewBuffer makes a buffer of height rows of pitch bytes, at least size
// bytes long (rounded up to the host's pages).
func NewBuffer(width, height, pitch uint32, size uint64) (*Buffer, error) {
	hp := uint64(os.Getpagesize())
	size = (size + hp - 1) &^ (hp - 1)
	fd, err := unix.MemfdCreate("bacon-scanout", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "bacon-scanout")
	if err := f.Truncate(int64(size)); err != nil {
		f.Close()
		return nil, err
	}
	mem, err := unix.Mmap(fd, 0, int(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		f.Close()
		return nil, err
	}
	b := &Buffer{Size: size, Width: width, Height: height, Pitch: pitch, File: f, id: bufferID()}
	b.mem = mem
	b.Host = uintptrOf(mem)
	return b, nil
}

// NewBufferOf makes a buffer of f, size bytes of rows of pitch bytes from
// its start (a dma-buf of the GPU's, virgl.NewScanout). The buffer takes f.
func NewBufferOf(f *os.File, width, height, pitch uint32, size uint64) (*Buffer, error) {
	mem, err := unix.Mmap(int(f.Fd()), 0, int(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return nil, err
	}
	b := &Buffer{Size: size, Width: width, Height: height, Pitch: pitch, File: f, id: bufferID()}
	b.mem = mem
	b.Host = uintptrOf(mem)
	return b, nil
}

// Free unmaps and closes the buffer.
func (b *Buffer) Free() {
	if b.mem != nil {
		unix.Munmap(b.mem)
		b.mem = nil
	}
	if b.File != nil {
		b.File.Close()
		b.File = nil
	}
}

// inUse: nothing shows the buffer but the viewers, who said so.
func (b *Buffer) inUse() bool { return false }

// NewShmBuffer is NewBuffer: its memory is a memfd already, which others
// can map.
func NewShmBuffer(width, height, pitch uint32, size uint64) (*Buffer, error) {
	return NewBuffer(width, height, pitch, size)
}

func (b *Buffer) publish() {}
