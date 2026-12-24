//go:build !linux && !(darwin && arm64) && !windows

package screen

import "os"

// Without such buffers, the kernel uses memory of its own for scanout.

// NewBuffer reports that this system has no buffers that viewers show.
func NewBuffer(width, height, pitch uint32, size uint64) (*Buffer, error) {
	return nil, ErrUnsupported
}

// Free does nothing: there are no such buffers.
func (b *Buffer) Free() {}

// inUse: nothing shows the buffer but the viewers, who said so.
func (b *Buffer) inUse() bool { return false }

// NewShmBuffer reports that this system has no buffers that viewers show.
func NewShmBuffer(width, height, pitch uint32, size uint64) (*Buffer, error) {
	return nil, ErrUnsupported
}

func (b *Buffer) publish() {}

// NewBufferOf reports that this system has no such buffers.
func NewBufferOf(f *os.File, width, height, pitch uint32, size uint64) (*Buffer, error) {
	return nil, ErrUnsupported
}
