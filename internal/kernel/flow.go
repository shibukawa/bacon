package kernel

import (
	"bytes"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// Burst is data that went one way on a TCP connection of the container, with
// no pause longer than burstGap and nothing the other way in between. A large
// answer is one burst; one that is written in pieces with pauses, like chunks
// of HTTP, is several. Requests that follow each other quickly, like commands
// of Redis, are a burst each, as each is answered before the next.
type Burst struct {
	Conn       uint64         // number of the connection, unique in the kernel
	Out        bool           // sent by the container; else received
	Incoming   bool           // the connection was accepted from outside
	Peer       netip.AddrPort // the other side
	Start, End int64          // Unix ns
	Bytes      int64
	// Shared is set if the connection carries several requests at a time, as
	// HTTP/2 does. Its data then belongs to none of them in particular.
	Shared bool `json:",omitempty"`
}

// burstGap ends a burst. Pieces of one write are closer, while a program that
// streams waits longer between its chunks.
const burstGap = 10 * int64(time.Millisecond)

// flow follows the bursts of a socket while the kernel is watched.
type flow struct {
	mu     sync.Mutex
	conn   uint64
	open   [2]Burst // received, sent; Bytes is 0 if there is none
	timer  [2]*time.Timer
	last   int         // the way that data went last
	begun  atomic.Bool // data went through it, also when not watched
	shared atomic.Bool
}

// tlsHandshake starts a record of TLS that the client starts with; h2 is how
// its hello offers HTTP/2.
const tlsHandshake, alpnH2 = 0x16, "\x02h2"

// isShared reports whether the first data of a connection starts one that
// carries several requests at a time. Over TLS it is enough that the client
// offers HTTP/2, as it is not known whether the server takes it.
func isShared(b []byte) bool {
	return bytes.HasPrefix(b, []byte(http2Preface)) || len(b) > 0 && b[0] == tlsHandshake && bytes.Contains(b, []byte(alpnH2))
}

// carried tells the flow of s that the data b went one way from start until
// now.
func (s *socket) carried(out bool, b []byte, start int64) {
	k, n := s.k, len(b)
	if n <= 0 || k.OnBurst == nil || s.family == AF_UNIX || s.hostPeer {
		return
	}
	f := &s.flow
	if f.begun.CompareAndSwap(false, true) && isShared(b) {
		f.shared.Store(true)
	}
	if !k.watched() {
		return
	}
	now, d := preciseNow(), 0
	if out {
		d = 1
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.conn == 0 {
		f.conn = k.flows.Add(1)
	}
	o := &f.open[d]
	if o.Bytes > 0 && (start-o.End > burstGap || f.last != d) {
		k.OnBurst(*o)
		o.Bytes = 0
	}
	if o.Bytes == 0 {
		*o = Burst{Conn: f.conn, Out: out, Incoming: s.incoming, Peer: s.remote.ap, Start: start, Shared: f.shared.Load()}
		if f.timer[d] == nil {
			f.timer[d] = time.AfterFunc(time.Duration(burstGap), func() { s.pause(d) })
		} else {
			f.timer[d].Reset(time.Duration(burstGap))
		}
	}
	o.End, o.Bytes, f.last = now, o.Bytes+int64(n), d
}

// flowConn returns Burst.Conn of s, or 0 if no burst was seen.
func (s *socket) flowConn() uint64 {
	s.flow.mu.Lock()
	defer s.flow.mu.Unlock()
	return s.flow.conn
}

// pause ends the burst of one way if nothing went there for burstGap.
func (s *socket) pause(d int) {
	f := &s.flow
	f.mu.Lock()
	defer f.mu.Unlock()
	b := &f.open[d]
	if b.Bytes == 0 {
		return
	}
	if left := b.End + burstGap - preciseNow(); left > 0 {
		f.timer[d].Reset(time.Duration(left))
		return
	}
	s.k.OnBurst(*b)
	b.Bytes = 0
}
