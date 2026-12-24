package kernel

import (
	"net/netip"
	"time"
)

// What came back for an echo request that the host sent (hostEcho).
const (
	echoNone         = iota // nothing in time
	echoReply               // the echo reply
	echoTimeExceeded        // a router on the way, when the TTL ran out
	echoUnreachable         // destination unreachable (code in echoResult)
)

// echoResult is the answer to an echo request: its kind, where it came from
// (the destination, or a router), the reply's data and TTL, and the code of
// an unreachable.
type echoResult struct {
	kind int
	from netip.Addr
	data []byte
	ttl  int
	code byte
}

// echoProbe is an echo request to send from the host: ttl 0 is the host's
// default.
type echoProbe struct {
	dst     netip.Addr
	id, seq uint16
	data    []byte
	ttl     int
	timeout time.Duration
}

// v4Code is the ICMPv4 code of an ICMPv6 destination unreachable code, as
// echoResult has them: no route, address and port unreachable.
func v4Code(code byte) byte {
	switch code {
	case 3:
		return 1
	case 4:
		return 3
	}
	return 0
}
