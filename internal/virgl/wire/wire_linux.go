// Package wire is how a container's process and its GPU helper (package
// helper) talk over a Unix socket: messages with a fixed header, some bytes
// and perhaps a file descriptor.
package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

	"golang.org/x/sys/unix"
)

// What a message asks for. Those with Seq 0 have no answer; an answer has
// the Op and Seq of the request.
const (
	OpInit      = 1 + iota // the helper's first message, unasked. Data: the devices
	OpCapset               // A: capset. Answer's Data: the capset
	OpCreate               // A: context, capset; Data: name
	OpDestroy              // A: context
	OpSubmit               // A: context; Data: commands
	OpFence                // A: context, ring, fence
	OpBlob                 // A: resource, context, memory, flags, blob, size
	OpAttach               // A: context, resource
	OpDetach               // A: context, resource
	OpExport               // A: resource. Answer: FD, A: offset in it
	OpUnref                // A: resource
	OpFenceDone            // from the helper. A: context, ring, fence
	OpScanout              // A: row bytes, rows. Answer: FD (a dma-buf of the GPU's), A: its row bytes
	OpImport               // A: resource, size; FD: a dma-buf or a memfd, which the helper keeps
)

const (
	headerSize = 64

	// MaxRequest is the most Data that the helper takes (as much as the
	// kernel takes from a guest at once); MaxAnswer, the most that it sends.
	MaxRequest = 64 << 20
	MaxAnswer  = 1 << 20
)

// Msg is a message.
type Msg struct {
	Op, Seq uint32
	Err     int32 // of an answer: 0, or what the library returned (Data says more)
	A       [6]uint64
	Data    []byte
	FD      int // NoFD: none; whoever receives one closes it
}

// NoFD is Msg.FD of a message without one.
const NoFD = -1

// Conn is one end of the socket, which is blocking. One goroutine may
// receive while any number send.
type Conn struct {
	fd  int
	max uint32
	mu  sync.Mutex // held while a message is sent
}

// New takes over the socket fd. max is the most Data to take.
func New(fd int, max uint32) *Conn { return &Conn{fd: fd, max: max} }

// Shutdown ends the connection for both ends; a Recv that waits returns.
func (c *Conn) Shutdown() { unix.Shutdown(c.fd, unix.SHUT_RDWR) }

// Close closes the socket. Nobody may use c any more.
func (c *Conn) Close() { unix.Close(c.fd) }

// Send sends m. m.FD stays the caller's.
func (c *Conn) Send(m *Msg) error {
	var h [headerSize]byte
	le := binary.LittleEndian
	le.PutUint32(h[0:], m.Op)
	le.PutUint32(h[4:], m.Seq)
	le.PutUint32(h[8:], uint32(m.Err))
	le.PutUint32(h[12:], uint32(len(m.Data)))
	for i, a := range m.A {
		le.PutUint64(h[16+8*i:], a)
	}
	var rights []byte
	if m.FD != NoFD {
		rights = unix.UnixRights(m.FD)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	head, data := h[:], m.Data
	for len(head)+len(data) > 0 {
		iov := make([][]byte, 0, 2)
		if len(head) > 0 {
			iov = append(iov, head)
		}
		if len(data) > 0 {
			iov = append(iov, data)
		}
		n, err := unix.SendmsgBuffers(c.fd, iov, rights, nil, unix.MSG_NOSIGNAL)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		rights = nil // went with the first bytes
		k := min(n, len(head))
		head, data = head[k:], data[n-k:]
	}
	return nil
}

// Recv receives a message, io.EOF at the end.
func (c *Conn) Recv() (_ *Msg, err error) {
	m := &Msg{FD: NoFD}
	defer func() {
		if err != nil && m.FD != NoFD {
			unix.Close(m.FD)
		}
	}()
	var h [headerSize]byte
	for n := 0; n < headerSize; {
		oob := make([]byte, unix.CmsgSpace(4*4))
		k, on, _, _, err := unix.Recvmsg(c.fd, h[n:], oob, unix.MSG_CMSG_CLOEXEC)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := m.takeFD(oob[:on]); err != nil {
			return nil, err
		}
		if k == 0 {
			if n == 0 {
				return nil, io.EOF
			}
			return nil, io.ErrUnexpectedEOF
		}
		n += k
	}
	le := binary.LittleEndian
	m.Op, m.Seq, m.Err = le.Uint32(h[0:]), le.Uint32(h[4:]), int32(le.Uint32(h[8:]))
	for i := range m.A {
		m.A[i] = le.Uint64(h[16+8*i:])
	}
	size := le.Uint32(h[12:])
	if size > c.max {
		return nil, fmt.Errorf("a message of %d bytes", size)
	}
	m.Data = make([]byte, size)
	for n := 0; n < len(m.Data); {
		k, err := unix.Read(c.fd, m.Data[n:])
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return nil, err
		}
		if k == 0 {
			return nil, io.ErrUnexpectedEOF
		}
		n += k
	}
	return m, nil
}

// takeFD puts the descriptor in the control message oob, if any, in m.FD.
func (m *Msg) takeFD(oob []byte) error {
	if len(oob) == 0 {
		return nil
	}
	cs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return err
	}
	var all []int
	for _, c := range cs {
		fds, err := unix.ParseUnixRights(&c)
		if err == nil {
			all = append(all, fds...)
		}
	}
	if len(all) == 1 && m.FD == NoFD {
		m.FD = all[0]
		return nil
	}
	for _, fd := range all {
		unix.Close(fd)
	}
	return errors.New("not one descriptor in a message")
}
