package kernel

import (
	"encoding/binary"
	"net"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// Socket options that do something. The others are only kept, so that
// getsockopt returns what was set.
const (
	TCP_NODELAY   = 1
	TCP_KEEPIDLE  = 4
	TCP_KEEPINTVL = 5
	TCP_KEEPCNT   = 6

	SO_RCVBUFFORCE = 33
	SO_SNDBUFFORCE = 32

	// Linux's defaults and limits (net.core.rmem_max/wmem_max and
	// SOCK_MIN_RCVBUF/SNDBUF), for what SO_RCVBUF and SO_SNDBUF report.
	sockBufMax    = 212992
	sockMinRcvBuf = 2304
	sockMinSndBuf = 4608
)

// sockTimeout returns SO_RCVTIMEO or SO_SNDTIMEO, -1 for none.
func (s *socket) sockTimeout(name int) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.timeoutLocked(name)
}

func (s *socket) timeoutLocked(name int) time.Duration {
	b, ok := s.opts[[2]int{SOL_SOCKET, name}]
	if !ok || len(b) < 16 {
		return -1
	}
	d := time.Duration(binary.LittleEndian.Uint64(b[0:]))*time.Second + time.Duration(binary.LittleEndian.Uint64(b[8:]))*time.Microsecond
	if d <= 0 {
		return -1
	}
	return d
}

// optInt returns an int option, def if it was not set. Called with s.mu held.
func (s *socket) optInt(level, name, def int) int {
	b, ok := s.opts[[2]int{level, name}]
	if !ok || len(b) == 0 {
		return def
	}
	if len(b) < 4 {
		return int(b[0])
	}
	return int(int32(binary.LittleEndian.Uint32(b)))
}

// sockWait blocks a send, receive, accept or connect until ch fires or the
// deadline passes (EAGAIN). As on Linux, a call that has a timeout is not
// restarted after a signal handler: it fails with EINTR.
func (t *Thread) sockWait(ch <-chan struct{}, dl deadline) error {
	rem := dl.remaining()
	if rem == 0 {
		return EAGAIN
	}
	switch err := t.Block(ch, rem); err {
	case nil:
		return nil
	case ETIMEDOUT:
		return EAGAIN
	}
	if !dl.forever {
		return EINTR
	}
	return ERESTARTSYS
}

// applyConnOpts gives a host connection the options of the guest socket
// that it carries: Nagle's algorithm, keepalive and SO_LINGER. Called with
// s.mu held.
func (s *socket) applyConnOpts(c net.Conn) {
	tc, ok := c.(*net.TCPConn)
	if !ok {
		return
	}
	// The host side sends at once unless the guest asks for Nagle's
	// algorithm: the guest already decided how much to send.
	tc.SetNoDelay(s.optInt(IPPROTO_TCP, TCP_NODELAY, 1) != 0)
	// Go turns keepalive on for every connection; Linux leaves it off until
	// SO_KEEPALIVE, and then probes after 2 hours, every 75 s, 9 times.
	tc.SetKeepAliveConfig(net.KeepAliveConfig{
		Enable:   s.optInt(SOL_SOCKET, SO_KEEPALIVE, 0) != 0,
		Idle:     time.Duration(s.optInt(IPPROTO_TCP, TCP_KEEPIDLE, 7200)) * time.Second,
		Interval: time.Duration(s.optInt(IPPROTO_TCP, TCP_KEEPINTVL, 75)) * time.Second,
		Count:    s.optInt(IPPROTO_TCP, TCP_KEEPCNT, 9),
	})
	if on, secs := s.linger(); on {
		tc.SetLinger(secs)
	} else {
		tc.SetLinger(-1)
	}
}

// linger returns SO_LINGER. Called with s.mu held.
func (s *socket) linger() (on bool, secs int) {
	b, ok := s.opts[[2]int{SOL_SOCKET, SO_LINGER}]
	if !ok || len(b) < 8 {
		return false, 0
	}
	return binary.LittleEndian.Uint32(b) != 0, int(int32(binary.LittleEndian.Uint32(b[4:])))
}

// lingerTime is how long close waits for the data of s to go out: the time
// of SO_LINGER if it is on, for a TCP connection to the host or another
// container. 0: it does not wait.
func (s *socket) lingerTime() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	on, secs := s.linger()
	if !on || secs <= 0 || s.family == AF_UNIX || !s.stream() || s.conn == nil || s.txDone == nil {
		return 0
	}
	return time.Duration(secs) * time.Second
}

// linger is close of a socket with SO_LINGER on, as on Linux: if this was
// the last reference, it waits until all the data is sent, the host's
// socket included (hostUnsent), until the time is up or a signal comes. The
// descriptor is gone either way, and close succeeds.
func (t *Thread) linger(s *socket, d time.Duration) {
	s.mu.Lock()
	closed, conn, done := s.state == ssClosed, s.conn, s.txDone
	s.mu.Unlock()
	if !closed {
		return // another descriptor still has it
	}
	end := time.Now().Add(d)
	ch := done
	for {
		select {
		case <-done:
			ch = nil // from now on, poll the host's socket
			if n, ok := hostUnsent(conn); !ok || n == 0 {
				return
			}
		default:
		}
		left := time.Until(end)
		if left <= 0 {
			return
		}
		if err := t.Block(ch, min(left, 2*time.Millisecond)); err == EINTR {
			return
		}
	}
}

// abortive reports whether closing s resets the connection (SO_LINGER on
// with a time of 0). Called with s.mu held.
func (s *socket) abortive() bool {
	on, secs := s.linger()
	return on && secs == 0 && s.family != AF_UNIX && s.stream()
}

// checkSockopt validates a value for setsockopt as Linux does, and
// normalizes it for storing.
func (s *socket) checkSockopt(level, name int, b []byte) ([]byte, error) {
	need := 0
	switch {
	case level == SOL_SOCKET && (name == SO_RCVTIMEO || name == SO_SNDTIMEO):
		if len(b) < 16 {
			return nil, EINVAL
		}
		usec := int64(binary.LittleEndian.Uint64(b[8:]))
		if usec < 0 || usec >= 1e6 {
			return nil, EDOM
		}
		if int64(binary.LittleEndian.Uint64(b)) < 0 {
			// A negative time is no timeout.
			return make([]byte, 16), nil
		}
		return b[:16], nil
	case level == SOL_SOCKET && name == SO_LINGER:
		need = 8
	case level == SOL_SOCKET && (name == SO_RCVBUF || name == SO_SNDBUF || name == SO_RCVBUFFORCE || name == SO_SNDBUFFORCE),
		level == SOL_SOCKET && (name == SO_KEEPALIVE || name == SO_REUSEADDR || name == SO_REUSEPORT || name == SO_PASSCRED):
		need = 4
	case level == IPPROTO_TCP && (name == TCP_NODELAY || name == TCP_KEEPIDLE || name == TCP_KEEPINTVL || name == TCP_KEEPCNT):
		if !s.stream() || s.family == AF_UNIX {
			return nil, EOPNOTSUPP
		}
		if len(b) < 4 {
			return nil, EINVAL
		}
		v := int32(binary.LittleEndian.Uint32(b))
		switch name {
		case TCP_KEEPIDLE, TCP_KEEPINTVL:
			if v < 1 || v > 32767 {
				return nil, EINVAL
			}
		case TCP_KEEPCNT:
			if v < 1 || v > 127 {
				return nil, EINVAL
			}
		}
		return b[:4], nil
	}
	if len(b) < need {
		return nil, EINVAL
	}
	if need > 0 {
		b = b[:need]
	}
	switch {
	case level == SOL_SOCKET && (name == SO_RCVBUF || name == SO_SNDBUF || name == SO_RCVBUFFORCE || name == SO_SNDBUFFORCE):
		// Linux doubles the value for its bookkeeping and reports that.
		v := int64(int32(binary.LittleEndian.Uint32(b)))
		if name == SO_RCVBUF || name == SO_SNDBUF {
			v = min(v, sockBufMax)
		}
		v *= 2
		lo := int64(sockMinRcvBuf)
		if name == SO_SNDBUF || name == SO_SNDBUFFORCE {
			lo = sockMinSndBuf
		}
		v = max(v, lo)
		out := make([]byte, 4)
		binary.LittleEndian.PutUint32(out, uint32(min(v, 1<<31-1)))
		return out, nil
	}
	return b, nil
}

// sockoptDefault is what getsockopt returns for an option that was not set.
func (s *socket) sockoptDefault(level, name int) []byte {
	i32 := func(v int) []byte {
		b := make([]byte, 4)
		binary.LittleEndian.PutUint32(b, uint32(v))
		return b
	}
	switch {
	case level == SOL_SOCKET && (name == SO_RCVTIMEO || name == SO_SNDTIMEO):
		return make([]byte, 16)
	case level == SOL_SOCKET && name == SO_LINGER:
		return make([]byte, 8)
	case level == SOL_SOCKET && (name == SO_SNDBUF || name == SO_RCVBUF):
		return i32(sockBufMax)
	case level == IPPROTO_TCP && name == TCP_KEEPIDLE:
		return i32(7200)
	case level == IPPROTO_TCP && name == TCP_KEEPINTVL:
		return i32(75)
	case level == IPPROTO_TCP && name == TCP_KEEPCNT:
		return i32(9)
	case level == IPPROTO_IP && (name == IP_MULTICAST_TTL || name == IP_MULTICAST_LOOP),
		level == IPPROTO_IPV6 && (name == IPV6_MULTICAST_HOPS || name == IPV6_MULTICAST_LOOP):
		return i32(1)
	case level == IPPROTO_IP && name == IP_MULTICAST_IF:
		return make([]byte, 4) // INADDR_ANY
	}
	return i32(0)
}
