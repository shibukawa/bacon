//go:build windows

// Package shim runs a container in a child process ("tct shim") on behalf
// of the API daemon.
//
// WHP lets only one partition per process have guest memory mapped (a
// second WHvMapGpaRange fails with ERROR_VID_PARTITION_ALREADY_EXISTS until
// the first partition is closed), so a daemon that runs several containers
// needs one process per container. The daemon talks to the shim over the
// shim's standard input and output with frames:
//
//	type uint8 | channel uint32 | length uint32 | payload
//
// Calls (daemon to shim) and replies are JSON. Data frames carry a stream's
// standard input (to the shim) or output (from it); channel is
// stream<<2 | fd. Stream 0 is the container's main process, others are
// exec'd processes. The shim exits when its container has stopped, and
// kills it when the daemon goes away (its input closes).
package shim

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

const (
	fCall  = 1 // daemon -> shim: call{ID, Op, Args}
	fReply = 2 // shim -> daemon: reply{ID, Result, Error}
	fData  = 3 // stdin (to shim) or output (from shim)
	fEOF   = 4 // end of a stream's stdin
	fExit  = 5 // shim -> daemon: a stream's process exited, payload = code
)

const maxFrame = 16 << 20

type call struct {
	ID   uint64          `json:"id"`
	Op   string          `json:"op"`
	Args json.RawMessage `json:"args,omitempty"`
}

type reply struct {
	ID     uint64          `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

func channel(stream uint32, fd int) uint32 { return stream<<2 | uint32(fd) }

// framer writes frames; safe for concurrent use.
type framer struct {
	mu sync.Mutex
	w  io.Writer
}

func (f *framer) send(typ byte, ch uint32, payload []byte) error {
	var hdr [9]byte
	hdr[0] = typ
	binary.LittleEndian.PutUint32(hdr[1:], ch)
	binary.LittleEndian.PutUint32(hdr[5:], uint32(len(payload)))
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := f.w.Write(payload)
	return err
}

func (f *framer) sendJSON(typ byte, ch uint32, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return f.send(typ, ch, b)
}

func readFrame(r io.Reader) (typ byte, ch uint32, payload []byte, err error) {
	var hdr [9]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		return
	}
	n := binary.LittleEndian.Uint32(hdr[5:])
	if n > maxFrame {
		return 0, 0, nil, fmt.Errorf("shim: frame of %d bytes", n)
	}
	payload = make([]byte, n)
	if _, err = io.ReadFull(r, payload); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return
	}
	return hdr[0], binary.LittleEndian.Uint32(hdr[1:]), payload, nil
}

// streamWriter sends writes as data frames on a channel.
type streamWriter struct {
	f  *framer
	ch uint32
}

func (w streamWriter) Write(p []byte) (int, error) {
	for off := 0; off < len(p); off += maxFrame / 2 {
		end := min(off+maxFrame/2, len(p))
		if err := w.f.send(fData, w.ch, p[off:end]); err != nil {
			return off, err
		}
	}
	return len(p), nil
}

var errClosed = errors.New("shim: connection closed")
