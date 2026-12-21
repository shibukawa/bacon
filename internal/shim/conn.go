// Package shim runs a container in a process of its own and controls it from
// the API server.
//
// Windows lets a process map guest memory for only one partition at a time
// (WHvMapGpaRange fails with ERROR_VID_PARTITION_ALREADY_EXISTS for the
// second one), so one process cannot run several containers. The server
// starts "bacon shim" for each container and talks to it over the child's stdin
// and stdout. Closing its stdin ends the container, which also
// happens when the server dies.
//
// The child lives from the first start of the container until it is removed or
// the server ends. The directory tree of the writable layer is in its memory.
// For a container that outlives the server (see Launch) it saves the tree
// after each run, and the child of a later server goes on from that.
package shim

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

	json "github.com/goccy/go-json"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/httptap"
	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/otlp"
)

// message is sent in both directions. ID names a request or a container
// process; a process has the ID of the request that started it.
type message struct {
	Op string
	ID uint64 `json:",omitempty"`

	// Requests, answered by opReply with the same ID.
	Start    *startRequest           `json:",omitempty"`
	Exec     *container.ExecSpec     `json:",omitempty"`
	Files    *container.FilesRequest `json:",omitempty"` // with Start, which says how to open the container
	Stdin    bool                    `json:",omitempty"` // with Start and Exec: opData follows
	Error    string                  `json:",omitempty"`
	PID      int                     `json:",omitempty"` // reply to Start and Exec
	OOM      bool                    `json:",omitempty"` // with opExit of the main process: memory ran out
	Procs    []kernel.ProcInfo       `json:",omitempty"` // reply to opTop
	Stats    *Stats                  `json:",omitempty"` // reply to opStats
	NewID    string                  `json:",omitempty"` // with opCheckpoint
	Handle   uint64                  `json:",omitempty"` // reply to opCheckpoint: of the open checkpoint file, in the child
	Ports    map[uint16]string       `json:",omitempty"` // reply to opPorts: TCP
	UDPPorts map[uint16]string       `json:",omitempty"` // and UDP
	Addr     string                  `json:",omitempty"` // reply to Start: where peers connect
	Peers    []kernel.Peer           `json:",omitempty"` // with opPeers
	Spans    *otlp.Batch             `json:",omitempty"` // with opSpans
	Seen     []kernel.Sighting       `json:",omitempty"` // with opSeen
	Flow     []kernel.Burst          `json:",omitempty"` // with opFlow
	Times    [][2]int64              `json:",omitempty"` // with opUsed: starts and ends in Unix ns
	Used     []*otlp.Used            `json:",omitempty"` // reply to opUsed
	Dir      string                  `json:",omitempty"` // with opKeep; empty: forget them
	Contents bool                    `json:",omitempty"` // with opKeep: also the files in the requests
	Kept     *httptap.File           `json:",omitempty"` // with opKept
	File     uint64                  `json:",omitempty"` // with opContent: its ID
	Limits   *kernel.Limits          `json:",omitempty"` // with opLimits
	Dial     string                  `json:",omitempty"` // with opDial: what it connects to

	// Notifications.
	Signal     int    `json:",omitempty"`
	Rows, Cols uint16 `json:",omitempty"`
	Code       int    `json:",omitempty"`

	// Streams: the server sends stdin, the child stdout (1) and stderr (2).
	Stream int    `json:",omitempty"`
	Data   []byte `json:"-"`          // follows the JSON as it is
	Size   int    `json:",omitempty"` // with opAck
}

const (
	opStart      = "start" // run the container's main process
	opExec       = "exec"
	opFiles      = "files"
	opTop        = "top"
	opStats      = "stats"
	opCheckpoint = "checkpoint" // write the state for a copy
	opPorts      = "ports"
	opUsed       = "used"   // what the container used in some times, as far as it was watched
	opRemove     = "remove" // delete the files at the end; has no reply
	opReply      = "reply"
	opPeers      = "peers" // replaces the other containers that can be reached; has no reply

	opSignal = "signal" // to the main process
	opKill   = "kill"   // all processes
	opResize = "resize" // terminal of process ID
	opExit   = "exit"   // process ID ended

	opSpans = "spans" // traces that programs sent; only with startRequest.Spans
	opWatch = "watch" // look for requests with traces for watchTime; has no reply
	opSeen  = "seen"  // such requests
	opFlow  = "flow"  // data that went through connections meanwhile
	opKeep  = "keep"  // keep files that go through HTTP, for some seconds; has no reply
	opKept  = "kept"  // such a file, without its content
	// opContent asks for a file from the byte Size on. The reply has some of
	// it in Data, and the size of all in Size.
	opContent = "content"

	opPause   = "pause"   // stop all threads
	opUnpause = "unpause" // let them go on
	opLimits  = "limits"  // change them; has no reply

	opKillGroup = "killgroup" // process ID, started by opExec, and its children

	opDial = "dial" // the child opens a connection to the server, see tunnels

	opData  = "data"
	opEOF   = "eof"   // the sender has no more data
	opAck   = "ack"   // the receiver consumed Size bytes
	opClose = "close" // the receiver takes no more data
)

type startRequest struct {
	Root    string // image store
	Cache   string // its cache of layers (image.Store.Cache)
	ID      string // container ID
	Spec    container.Spec
	Trace   bool
	Restore bool // continue from the checkpoint written for ID
	// Checkpoint is a handle of the open checkpoint file in the child, or
	// 0: then it opens the file.
	Checkpoint uint64 `json:",omitempty"`
	// Hypervisor is a handle in the child of the token for making the VM
	// (container.HypervisorToken), or 0.
	Hypervisor uint64 `json:",omitempty"`
	Keep       bool   // the files outlive this process, unless opRemove comes
	Spans      bool   // receive traces from the programs
	ForwardTo  string `json:",omitempty"` // URL that gets these traces too, or only this URL without Spans
}

// Stats is the resource use of a container.
type Stats struct {
	Used, Limit uint64 // memory in bytes
	kernel.Usage
}

// conn writes messages; each side reads them in one loop that must not block,
// because everything the two processes exchange passes through it.
//
// On the wire a message is the lengths of the JSON and of Data (uint32, little
// endian), then both. The JSON is written and read with goccy/go-json: every
// line of output and its acknowledgement is a message, and it takes a third
// of the time of encoding/json.
type conn struct {
	mu  sync.Mutex
	w   io.Writer
	buf []byte
}

func (c *conn) send(m message) error {
	js, err := json.Marshal(m)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	b := binary.LittleEndian.AppendUint32(c.buf[:0], uint32(len(js)))
	b = binary.LittleEndian.AppendUint32(b, uint32(len(m.Data)))
	b = append(append(b, js...), m.Data...)
	c.buf = b
	_, err = c.w.Write(b)
	return err
}

// maxMessage limits what a damaged length can allocate.
const maxMessage = 64 << 20

// receive reads the next message. The error is io.EOF at the end of the input.
func receive(r *bufio.Reader) (m message, err error) {
	var head [8]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return m, err
	}
	nj, nd := binary.LittleEndian.Uint32(head[:]), binary.LittleEndian.Uint32(head[4:])
	if nj > maxMessage || nd > maxChunk {
		return m, fmt.Errorf("shim: message of %d+%d bytes", nj, nd)
	}
	b := make([]byte, nj+nd)
	if _, err := io.ReadFull(r, b); err != nil {
		return m, io.ErrUnexpectedEOF
	}
	err = json.Unmarshal(b[:nj], &m)
	m.Data = b[nj:]
	return m, err
}

// A process may have this much output (or input) on the way that its
// receiver has not consumed. Without a limit a reader that stalls, such as a
// paused terminal, would stall all others or fill the memory.
const (
	window   = 1 << 20
	maxChunk = 64 << 10
)

var errClosed = errors.New("stream closed")

// sender is the sending end of a process's input or output.
type sender struct {
	c  *conn
	id uint64

	mu     sync.Mutex
	wake   *sync.Cond
	credit int
	free   bool // do not wait for credit
	err    error
}

func newSender(c *conn, id uint64) *sender {
	s := &sender{c: c, id: id, credit: window}
	s.wake = sync.NewCond(&s.mu)
	return s
}

func (s *sender) write(stream int, p []byte) (int, error) {
	done := 0
	for done < len(p) {
		s.mu.Lock()
		for s.credit <= 0 && !s.free && s.err == nil {
			s.wake.Wait()
		}
		if s.err != nil {
			defer s.mu.Unlock()
			return done, s.err
		}
		n := min(len(p)-done, maxChunk)
		if !s.free {
			n = min(n, s.credit)
		}
		s.credit -= n
		s.mu.Unlock()
		if err := s.c.send(message{Op: opData, ID: s.id, Stream: stream, Data: p[done : done+n]}); err != nil {
			return done, err
		}
		done += n
	}
	return done, nil
}

func (s *sender) ack(n int) {
	s.mu.Lock()
	s.credit += n
	s.mu.Unlock()
	s.wake.Broadcast()
}

// setFree lifts or restores the limit.
func (s *sender) setFree(on bool) {
	s.mu.Lock()
	s.free = on
	s.mu.Unlock()
	s.wake.Broadcast()
}

// stop makes current and later writes fail.
func (s *sender) stop() {
	s.mu.Lock()
	s.err = errClosed
	s.mu.Unlock()
	s.wake.Broadcast()
}

// streamWriter writes to one stream of a sender.
type streamWriter struct {
	s      *sender
	stream int
}

func (w streamWriter) Write(p []byte) (int, error) { return w.s.write(w.stream, p) }

type chunk struct {
	stream int
	data   []byte
}

// receiver queues what a sender wrote until it is consumed. stdout and stderr
// share one queue, which keeps their order.
type receiver struct {
	c  *conn
	id uint64

	mu     sync.Mutex
	wake   *sync.Cond
	chunks []chunk
	eof    bool
	rest   []byte // of the chunk that Read returned partially
	size   int    // of that chunk
}

func newReceiver(c *conn, id uint64) *receiver {
	r := &receiver{c: c, id: id}
	r.wake = sync.NewCond(&r.mu)
	return r
}

func (r *receiver) push(c chunk) {
	r.mu.Lock()
	if !r.eof {
		r.chunks = append(r.chunks, c)
	}
	r.mu.Unlock()
	r.wake.Broadcast()
}

// finish marks the end of the data; what is queued can still be read.
func (r *receiver) finish() {
	r.mu.Lock()
	r.eof = true
	r.mu.Unlock()
	r.wake.Broadcast()
}

// discard drops the queue and makes the sender's writes fail.
func (r *receiver) discard() {
	r.mu.Lock()
	r.eof, r.chunks = true, nil
	r.mu.Unlock()
	r.wake.Broadcast()
	r.c.send(message{Op: opClose, ID: r.id})
}

// next waits for data and returns all that is queued for one stream in a row:
// clients take much longer for many small pieces than for a large one. The
// caller acknowledges it when it is consumed.
func (r *receiver) next() (chunk, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for len(r.chunks) == 0 {
		if r.eof {
			return chunk{}, false
		}
		r.wake.Wait()
	}
	c, n := r.chunks[0], 1
	for n < len(r.chunks) && r.chunks[n].stream == c.stream {
		c.data = append(c.data, r.chunks[n].data...)
		n++
	}
	r.chunks = r.chunks[n:]
	return c, true
}

func (r *receiver) ack(n int) { r.c.send(message{Op: opAck, ID: r.id, Size: n}) }

// Read makes the receiver usable as stdin. It is for one reader only.
func (r *receiver) Read(p []byte) (int, error) {
	if len(r.rest) == 0 {
		c, ok := r.next()
		if !ok {
			return 0, io.EOF
		}
		r.rest, r.size = c.data, len(c.data)
	}
	n := copy(p, r.rest)
	if r.rest = r.rest[n:]; len(r.rest) == 0 {
		r.ack(r.size)
	}
	return n, nil
}
