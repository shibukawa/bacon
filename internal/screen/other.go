//go:build !(darwin && arm64) && !windows && !linux

package screen

func (b *Buffer) machPort() uint32 { return 0 }

// Listen reports that there are no viewers here.
func (s *Server) Listen(name string) error { return ErrUnsupported }

// Client is a viewer's connection; there are none here.
type Client struct {
	Mode     Mode
	Rotation int
	Location Location
	Devices  []string
}

// Dial reports that there are no viewers here.
func Dial(name string) (*Client, error) { return nil, ErrUnsupported }

func (c *Client) Next() any                  { return Closed{} }
func (c *Client) Shown(seq uint64) error     { return ErrUnsupported }
func (c *Client) Input(evs ...Event) error   { return ErrUnsupported }
func (c *Client) Rotate(int) error           { return ErrUnsupported }
func (c *Client) SetLocation(Location) error { return ErrUnsupported }
func (c *Client) SendIME([]byte) error       { return ErrUnsupported }
func (c *Client) Close()                     {}

// Release does nothing.
func Release(surface uintptr) {}

// Memory has nothing to return here.
func Memory(surface uintptr) (uintptr, uint64) { return 0, 0 }
