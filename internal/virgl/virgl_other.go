//go:build !windows && !(darwin && arm64) && !(linux && (amd64 || arm64))

package virgl

import (
	"errors"
	"os"
)

// Supported reports whether this build can drive virglrenderer.
const Supported = false

func Locate() (string, error)                                          { return "", ErrUnavailable }
func Init() error                                                      { return ErrUnavailable }
func Capset(uint32) []byte                                             { return nil }
func CreateContext(uint32, uint32, string, func(uint32, uint64)) error { return ErrUnavailable }
func DestroyContext(uint32)                                            {}
func Submit(uint32, []byte) error                                      { return ErrUnavailable }
func CreateFence(uint32, uint32, uint64) error                         { return ErrUnavailable }
func CreateBlob(uint32, uint32, uint32, uint32, uint64, uint64) error  { return ErrUnavailable }
func ImportShm(uint32, *os.File, uint64) error                         { return ErrUnavailable }
func Attach(uint32, uint32)                                            {}
func Detach(uint32, uint32)                                            {}
func Map(uint32) (uintptr, uint64, error)                              { return 0, 0, ErrUnavailable }
func Unmap(uint32)                                                     {}
func Unref(uint32)                                                     {}
func File(uint32) (*os.File, int64)                                    { return nil, 0 }
func Cache(uint32) uint32                                              { return CacheCached }

// ImportGPUMemory is for Windows, where virglrenderer imports the screen's
// buffers as the GPU's memory.
func ImportGPUMemory(uint32, uintptr, uint32, uint64, [16]byte) error { return ErrUnavailable }

// ScreensGPU is for Android's windows, which Venus does not draw here.
func ScreensGPU() error { return errors.New("virgl: this build of bacon gives containers no GPU") }

// NewScanout is for Linux, where screens' buffers that the GPU draws into
// are the GPU's.
func NewScanout(pitch, rows uint32) (*os.File, error) { return nil, ErrUnavailable }
