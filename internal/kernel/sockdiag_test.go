package kernel

import (
	"encoding/binary"
	"net/netip"
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
)

// TestSockDiag dumps the TCP sockets of a family as ss asks for them: the
// listening one comes with its state, port and inode, then the end of the
// dump; the other family has none.
func TestSockDiag(t *testing.T) {
	k := &Kernel{procs: map[int]*Process{}}
	p := &Process{k: k, FDs: NewFDTable()}
	k.procs[1] = p
	s := &socket{k: k, family: AF_INET6, typ: SOCK_STREAM, state: ssListening,
		local: sockAddr{family: AF_INET6, ap: netip.MustParseAddrPort("[::]:8080")}}
	s.ino.Store(4242)
	p.FDs.Install(NewFile(s, nil, O_RDWR, "socket:"), 0, false, 1024)
	th := &Thread{P: p}
	nl := &netlinkSock{k: k, pid: 3}
	le := binary.LittleEndian
	req := func(family byte) []byte {
		b := make([]byte, inetDiagReqV2Size)
		b[0], b[1] = family, 6
		le.PutUint32(b[4:], ^uint32(0))
		return nlmsg(sockDiagByFamily, nlmFRequest|nlmFDump, 5, 3, b)
	}
	out := nl.sockDiag(th, req(AF_INET6))
	if len(out) < 16+72 || le.Uint16(out[4:]) != sockDiagByFamily {
		t.Fatalf("answer %x", out)
	}
	m := out[16:]
	if m[0] != AF_INET6 || m[1] != 10 || binary.BigEndian.Uint16(m[4:]) != 8080 || le.Uint32(m[68:]) != 4242 {
		t.Errorf("inet_diag_msg %x", m[:72])
	}
	if rest := out[16+72:]; len(rest) < 16 || le.Uint16(rest[4:]) != nlmsgDone {
		t.Errorf("no end of the dump: %x", rest)
	}
	if out := nl.sockDiag(th, req(AF_INET)); le.Uint16(out[4:]) != nlmsgDone {
		t.Errorf("IPv4: %x", out)
	}
}
