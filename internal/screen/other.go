//go:build !(darwin && arm64)

package screen

// Without viewers, the kernel uses memory of its own for scanout buffers.

// NewBuffer reports that this system has no buffers that viewers show.
func NewBuffer(width, height, pitch uint32, size uint64) (*Buffer, error) {
	return nil, ErrUnsupported
}

// Free does nothing: there are no such buffers.
func (b *Buffer) Free() {}

func (b *Buffer) machPort() uint32 { return 0 }

// Listen reports that there are no viewers here.
func (s *Server) Listen(name string) error { return ErrUnsupported }

// Client is a viewer's connection; there are none here.
type Client struct{ Mode Mode }

// Dial reports that there are no viewers here.
func Dial(name string) (*Client, error) { return nil, ErrUnsupported }

func (c *Client) Next() any                { return Closed{} }
func (c *Client) Shown(seq uint64) error   { return ErrUnsupported }
func (c *Client) Input(evs ...Event) error { return ErrUnsupported }
func (c *Client) Close()                   {}

// Release does nothing.
func Release(surface uintptr) {}

// Memory has nothing to return here.
func Memory(surface uintptr) (uintptr, uint64) { return 0, 0 }
