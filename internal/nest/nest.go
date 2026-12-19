// Package nest is how a container runs its own Docker daemon
// (docker-in-docker). The dockerd of the container never runs: bacon answers
// in its place. The kernel of the container makes the sockets (see
// kernel/dockerd.go), and bacon serve keeps the containers, images and volumes
// of that daemon apart from all others (see api/nested.go). The two talk
// through connections that the container's process opens to bacon serve, whose
// kinds are below.
package nest

import (
	"encoding/json"
	"io"
	"strings"
	"sync"
)

const (
	// Control is open while the dockerd runs, and carries Messages.
	Control = "dockerd"
	// API is for the Docker Engine API of that daemon.
	API = "dockerd-api"
	// port is for a published port of one of its containers.
	port = "dockerd-port:"
)

// Port is the kind of a connection to the port published at addr.
func Port(addr string) string { return port + addr }

// ParsePort returns the address of a kind made by Port.
func ParsePort(what string) (addr string, ok bool) { return strings.CutPrefix(what, port) }

// Message goes over the control connection, as JSON.
type Message struct {
	// From bacon serve: Ready once, or Error if the daemon could not start.
	Ready bool   `json:",omitempty"`
	Error string `json:",omitempty"`
	// Listen and Close ask for a listener at an address of the container, and
	// for its end. The answer to Listen has the same ID, and Error if it failed.
	ID     int    `json:",omitempty"`
	Listen string `json:",omitempty"`
	Close  string `json:",omitempty"`
	// Stop comes from the container: dockerd was asked to end, so its
	// containers are stopped. They are killed if the connection just ends.
	// bacon serve closes the connection when that is done.
	Stop bool `json:",omitempty"`
}

// Conn sends and receives Messages.
type Conn struct {
	mu  sync.Mutex
	enc *json.Encoder
	dec *json.Decoder
}

func NewConn(c io.ReadWriter) *Conn {
	return &Conn{enc: json.NewEncoder(c), dec: json.NewDecoder(c)}
}

func (c *Conn) Send(m Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.enc.Encode(m)
}

// Receive may be called by one goroutine at a time.
func (c *Conn) Receive() (m Message, err error) {
	err = c.dec.Decode(&m)
	return m, err
}
