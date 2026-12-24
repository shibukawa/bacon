package kernel

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"time"

	"golang.org/x/sys/unix"
)

// hostEcho sends an ICMP echo request from the host and waits for what
// comes back, on a ping socket (net.ipv4.ping_group_range must have the
// user's group). Linux takes the identifier from the socket; the reply
// comes as data, the errors about the request (time exceeded, unreachable)
// in the socket's error queue (IP_RECVERR).
func hostEcho(p echoProbe) echoResult {
	v4 := p.dst.Is4()
	family, proto, typ, replyTyp := unix.AF_INET, unix.IPPROTO_ICMP, byte(8), byte(0)
	if !v4 {
		family, proto, typ, replyTyp = unix.AF_INET6, unix.IPPROTO_ICMPV6, 128, 129
	}
	fd, err := unix.Socket(family, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, proto)
	if err != nil {
		return echoResult{}
	}
	defer unix.Close(fd)
	var sa unix.Sockaddr
	if v4 {
		unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_RECVERR, 1)
		unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_RECVTTL, 1)
		if p.ttl > 0 {
			unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_TTL, p.ttl)
		}
		sa = &unix.SockaddrInet4{Addr: p.dst.As4()}
	} else {
		unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_RECVERR, 1)
		unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_RECVHOPLIMIT, 1)
		if p.ttl > 0 {
			unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_UNICAST_HOPS, p.ttl)
		}
		sa = &unix.SockaddrInet6{Addr: p.dst.As16()}
	}
	msg := make([]byte, 8, 8+len(p.data))
	msg[0] = typ
	binary.BigEndian.PutUint16(msg[6:], p.seq)
	msg = append(msg, p.data...)
	if err := unix.Sendto(fd, msg, 0, sa); err != nil {
		return echoResult{}
	}
	end := time.Now().Add(p.timeout)
	buf, oob := make([]byte, 65536), make([]byte, 512)
	for {
		left := time.Until(end)
		if left <= 0 {
			return echoResult{}
		}
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		if n, err := unix.Poll(fds, int(left.Milliseconds())+1); err != nil && err != unix.EINTR || n == 0 {
			if err == unix.EINTR {
				continue
			}
			return echoResult{}
		}
		if fds[0].Revents&unix.POLLERR != 0 {
			if r, ok := hostEchoError(fd, buf, oob, p.seq); ok {
				return r
			}
			continue
		}
		n, oobn, _, _, err := unix.Recvmsg(fd, buf, oob, unix.MSG_DONTWAIT)
		if err != nil {
			continue
		}
		if n < 8 || buf[0] != replyTyp || binary.BigEndian.Uint16(buf[6:]) != p.seq || !bytes.Equal(buf[8:n], p.data) {
			continue
		}
		ttl := 64
		if cms, err := unix.ParseSocketControlMessage(oob[:oobn]); err == nil {
			for _, cm := range cms {
				if (cm.Header.Type == unix.IP_TTL || cm.Header.Type == unix.IPV6_HOPLIMIT) && len(cm.Data) >= 4 {
					ttl = int(int32(binary.NativeEndian.Uint32(cm.Data)))
				}
			}
		}
		return echoResult{kind: echoReply, from: p.dst, data: append([]byte(nil), buf[8:n]...), ttl: ttl}
	}
}

// hostEchoError reads an error of the queue: sock_extended_err and the
// address of whom it came from.
func hostEchoError(fd int, buf, oob []byte, seq uint16) (echoResult, bool) {
	n, oobn, _, _, err := unix.Recvmsg(fd, buf, oob, unix.MSG_ERRQUEUE|unix.MSG_DONTWAIT)
	if err != nil || n < 8 || binary.BigEndian.Uint16(buf[6:]) != seq {
		return echoResult{}, false
	}
	cms, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil {
		return echoResult{}, false
	}
	for _, cm := range cms {
		if cm.Header.Type != unix.IP_RECVERR && cm.Header.Type != unix.IPV6_RECVERR || len(cm.Data) < 16 {
			continue
		}
		origin, typ, code := cm.Data[4], cm.Data[5], cm.Data[6]
		if origin != unix.SO_EE_ORIGIN_ICMP && origin != unix.SO_EE_ORIGIN_ICMP6 {
			continue
		}
		var from netip.Addr
		if off := cm.Data[16:]; len(off) >= 8 && binary.NativeEndian.Uint16(off) == unix.AF_INET {
			from = netip.AddrFrom4([4]byte(off[4:8]))
		} else if len(off) >= 24 && binary.NativeEndian.Uint16(off) == unix.AF_INET6 {
			from = netip.AddrFrom16([16]byte(off[8:24])).Unmap()
		}
		exceeded := origin == unix.SO_EE_ORIGIN_ICMP && typ == 11 || origin == unix.SO_EE_ORIGIN_ICMP6 && typ == 3
		if exceeded {
			return echoResult{kind: echoTimeExceeded, from: from}, true
		}
		if origin == unix.SO_EE_ORIGIN_ICMP6 {
			code = v4Code(code)
		}
		return echoResult{kind: echoUnreachable, from: from, code: code}, true
	}
	return echoResult{}, false
}
