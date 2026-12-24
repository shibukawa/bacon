package kernel

// Packet sockets (AF_PACKET) for Android, on a link with a DHCP server and
// nothing else: Android's IpClient asks DHCP for the address of eth0 over a
// packet socket, as on a device. The kernel answers (dhcp.go) with the
// container's address, its gateway and a DNS server, and the frames it
// answers with go to every packet socket of the interface. Other frames
// that programs send go nowhere: the guest's traffic leaves through its
// sockets, which the host carries.

import (
	"encoding/binary"
	"sync"

	. "github.com/shibukawa/bacon/internal/linux"
)

const (
	afPacket = 17
	ethPIP   = 0x0800
	ethPAll  = 0x0003
)

type packetSock struct {
	fileBase
	k     *Kernel
	typ   int // SOCK_RAW (with the Ethernet header) or SOCK_DGRAM
	mu    sync.Mutex
	proto uint16 // host order; 0 receives nothing
	index uint32 // bound interface; 0: all
	rx    [][]byte
	q     WaitQueue
}

// packetSocks are the open packet sockets, which frames of the link go to.
type packetSocks struct {
	mu sync.Mutex
	m  map[*packetSock]struct{}
}

func (t *Thread) newPacketSock(typ, proto, flags int) uint64 {
	k := t.P.k
	if !k.Android {
		k.Unsupported("socket family 17")
		return errno(EAFNOSUPPORT)
	}
	if !t.capable(capNetRaw) {
		return errno(EPERM)
	}
	if typ != SOCK_RAW && typ != SOCK_DGRAM {
		return errno(EPROTONOSUPPORT)
	}
	p := &packetSock{k: k, typ: typ, proto: ntohs(uint16(proto))}
	k.packets.mu.Lock()
	if k.packets.m == nil {
		k.packets.m = map[*packetSock]struct{}{}
	}
	k.packets.m[p] = struct{}{}
	k.packets.mu.Unlock()
	f := NewFile(p, nil, O_RDWR|flags&O_NONBLOCK, "socket:[packet]")
	return t.newFD(f, flags&O_CLOEXEC != 0)
}

func ntohs(v uint16) uint16 { return v>>8 | v<<8 }

func (p *packetSock) Release() {
	p.k.packets.mu.Lock()
	delete(p.k.packets.m, p)
	p.k.packets.mu.Unlock()
}

func (p *packetSock) Queue() *WaitQueue { return &p.q }

func (p *packetSock) Readiness(mask uint32) uint32 {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := uint32(POLLOUT)
	if len(p.rx) > 0 {
		r |= POLLIN
	}
	return r & mask
}

func (p *packetSock) Stat(*File) (Stat, error) {
	return Stat{Mode: S_IFSOCK | 0o777, Nlink: 1, Blksize: 4096}, nil
}

// msgSock is a socket that the kernel answers itself, without a socket of
// the host: packet sockets and ICMP sockets.
type msgSock interface {
	bind(t *Thread, addr, alen uint64) uint64
	connect(t *Thread, addr, alen uint64) uint64
	getsockname(t *Thread, addr, lenp uint64) uint64
	sendto(t *Thread, buf, length, addr, alen uint64) uint64
	recvfrom(t *Thread, buf, length, addr, lenp uint64, flags int, nonblock bool) uint64
	sendmsg(t *Thread, msg uint64) uint64
	recvmsg(t *Thread, msg uint64, flags int, nonblock bool) uint64
	sockInfo() (family, typ, proto int)
}

func (t *Thread) msgFile(fd int) (msgSock, bool) {
	f, err := t.getFile(fd)
	if err != nil {
		return nil, false
	}
	defer f.DecRef()
	s, ok := f.Ops.(msgSock)
	return s, ok
}

func (p *packetSock) sockInfo() (int, int, int) { return afPacket, p.typ, int(ntohs(p.proto)) }

func (p *packetSock) connect(*Thread, uint64, uint64) uint64 { return errno(EOPNOTSUPP) }

// bind takes sockaddr_ll: the protocol to receive and the interface.
func (p *packetSock) bind(t *Thread, addr, alen uint64) uint64 {
	var sa [20]byte
	if alen < 12 || t.P.MM.CopyIn(addr, sa[:min(alen, 20)]) != nil {
		return errno(EINVAL)
	}
	if binary.LittleEndian.Uint16(sa[0:]) != afPacket {
		return errno(EINVAL)
	}
	p.mu.Lock()
	p.proto = ntohs(binary.LittleEndian.Uint16(sa[2:]))
	p.index = binary.LittleEndian.Uint32(sa[4:])
	p.mu.Unlock()
	return 0
}

// llAddr is the sockaddr_ll of a frame from the gateway on interface index.
func llAddr(index uint32, proto uint16, mac [6]byte) []byte {
	sa := make([]byte, 20)
	le := binary.LittleEndian
	le.PutUint16(sa[0:], afPacket)
	le.PutUint16(sa[2:], ntohs(proto))
	le.PutUint32(sa[4:], index)
	le.PutUint16(sa[8:], 1) // ARPHRD_ETHER
	sa[10] = 0              // PACKET_HOST
	sa[11] = 6
	copy(sa[12:], mac[:])
	return sa
}

func (p *packetSock) getsockname(t *Thread, addr, lenp uint64) uint64 {
	p.mu.Lock()
	sa := llAddr(p.index, p.proto, [6]byte{})
	p.mu.Unlock()
	for _, l := range p.k.interfaces() {
		if l.index == binary.LittleEndian.Uint32(sa[4:]) {
			copy(sa[12:], l.mac[:])
		}
	}
	return errno(t.writeSockaddr(addr, lenp, sa))
}

// send takes a frame: with its Ethernet header (SOCK_RAW) or without, to
// the interface of addr (or the bound one).
func (p *packetSock) send(t *Thread, frame []byte, addr []byte) {
	p.mu.Lock()
	index := p.index
	p.mu.Unlock()
	if len(addr) >= 8 {
		if i := binary.LittleEndian.Uint32(addr[4:]); i != 0 {
			index = i
		}
	}
	var ip []byte
	if p.typ == SOCK_RAW {
		if len(frame) < 14 || binary.BigEndian.Uint16(frame[12:]) != ethPIP {
			return
		}
		ip = frame[14:]
	} else {
		if len(addr) >= 4 && ntohs(binary.LittleEndian.Uint16(addr[2:])) != ethPIP {
			return
		}
		ip = frame
	}
	if reply := p.k.dhcpAnswer(index, ip); reply != nil {
		p.k.toPacketSocks(index, reply)
	}
}

// toPacketSocks gives an IPv4 packet from the gateway to the packet
// sockets of interface index.
func (k *Kernel) toPacketSocks(index uint32, ip []byte) {
	var gw [6]byte
	copy(gw[:], gatewayMAC[:])
	var dst [6]byte
	for _, l := range k.interfaces() {
		if l.index == index {
			dst = l.mac
		}
	}
	frame := make([]byte, 14, 14+len(ip))
	copy(frame[0:], dst[:])
	copy(frame[6:], gw[:])
	binary.BigEndian.PutUint16(frame[12:], ethPIP)
	frame = append(frame, ip...)
	k.packets.mu.Lock()
	var to []*packetSock
	for p := range k.packets.m {
		to = append(to, p)
	}
	k.packets.mu.Unlock()
	for _, p := range to {
		p.mu.Lock()
		if (p.proto == ethPIP || p.proto == ethPAll) && (p.index == 0 || p.index == index) && len(p.rx) < 64 {
			b := frame
			if p.typ == SOCK_DGRAM {
				b = ip
			}
			p.rx = append(p.rx, append([]byte(nil), b...))
		}
		p.mu.Unlock()
		p.q.Notify()
	}
}

// next takes the next frame, waiting unless nonblock.
func (p *packetSock) next(t *Thread, peek, nonblock bool) ([]byte, error) {
	var ch chan struct{}
	for {
		p.mu.Lock()
		if len(p.rx) > 0 {
			b := p.rx[0]
			if !peek {
				p.rx = p.rx[1:]
			}
			p.mu.Unlock()
			return b, nil
		}
		p.mu.Unlock()
		if nonblock {
			return nil, EAGAIN
		}
		if ch == nil {
			ch = make(chan struct{}, 1)
			p.q.Subscribe(ch)
			defer p.q.Unsubscribe(ch)
			continue
		}
		if err := t.Block(ch, -1); err == EINTR {
			return nil, ERESTARTSYS
		}
	}
}

func (p *packetSock) Read(t *Thread, f *File, b []byte) (int, error) {
	r, err := p.next(t, false, f.NonBlock())
	if err != nil {
		return 0, err
	}
	return copy(b, r), nil
}

func (p *packetSock) Write(t *Thread, f *File, b []byte) (int, error) {
	p.send(t, b, nil)
	return len(b), nil
}

func (p *packetSock) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	if cmd == 0x541b { // FIONREAD
		p.mu.Lock()
		n := 0
		if len(p.rx) > 0 {
			n = len(p.rx[0])
		}
		p.mu.Unlock()
		return 0, t.P.MM.CopyOut(arg, binary.LittleEndian.AppendUint32(nil, uint32(n)))
	}
	return t.ifIoctl(cmd, arg)
}

func (p *packetSock) sendto(t *Thread, buf, length, addr, alen uint64) uint64 {
	b := make([]byte, min(length, 1<<16))
	if t.P.MM.CopyIn(buf, b) != nil {
		return errno(EFAULT)
	}
	var sa []byte
	if addr != 0 && alen >= 8 {
		sa = make([]byte, min(alen, 20))
		if t.P.MM.CopyIn(addr, sa) != nil {
			return errno(EFAULT)
		}
	}
	p.send(t, b, sa)
	return length
}

func (p *packetSock) recvfrom(t *Thread, buf, length, addr, lenp uint64, flags int, nonblock bool) uint64 {
	r, err := p.next(t, flags&MSG_PEEK != 0, nonblock || flags&MSG_DONTWAIT != 0)
	if err != nil {
		return errno(err)
	}
	n := min(uint64(len(r)), length)
	if t.P.MM.CopyOut(buf, r[:n]) != nil {
		return errno(EFAULT)
	}
	if addr != 0 {
		p.mu.Lock()
		sa := llAddr(p.index, ethPIP, gatewayMAC)
		p.mu.Unlock()
		t.writeSockaddr(addr, lenp, sa)
	}
	if flags&MSG_TRUNC != 0 {
		return uint64(len(r))
	}
	return n
}

func (p *packetSock) sendmsg(t *Thread, msg uint64) uint64 {
	var h [56]byte
	if t.P.MM.CopyIn(msg, h[:]) != nil {
		return errno(EFAULT)
	}
	le := binary.LittleEndian
	vec, err := t.readIovec(le.Uint64(h[16:]), int(le.Uint64(h[24:])))
	if err != nil {
		return errno(err)
	}
	data, err := t.gather(vec, 1<<16)
	if err != nil {
		return errno(err)
	}
	var sa []byte
	if name, nl := le.Uint64(h[0:]), le.Uint32(h[8:]); name != 0 && nl >= 8 {
		sa = make([]byte, min(nl, 20))
		if t.P.MM.CopyIn(name, sa) != nil {
			return errno(EFAULT)
		}
	}
	p.send(t, data, sa)
	return uint64(len(data))
}

func (p *packetSock) recvmsg(t *Thread, msg uint64, flags int, nonblock bool) uint64 {
	var h [56]byte
	if t.P.MM.CopyIn(msg, h[:]) != nil {
		return errno(EFAULT)
	}
	le := binary.LittleEndian
	vec, err := t.readIovec(le.Uint64(h[16:]), int(le.Uint64(h[24:])))
	if err != nil || len(vec) == 0 {
		return errno(EINVAL)
	}
	r, err := p.next(t, flags&MSG_PEEK != 0, nonblock || flags&MSG_DONTWAIT != 0)
	if err != nil {
		return errno(err)
	}
	rest, n := r, uint64(0)
	for _, v := range vec {
		k := min(uint64(len(rest)), v[1])
		if t.P.MM.CopyOut(v[0], rest[:k]) != nil {
			return errno(EFAULT)
		}
		rest, n = rest[k:], n+k
	}
	if name := le.Uint64(h[0:]); name != 0 {
		p.mu.Lock()
		sa := llAddr(p.index, ethPIP, gatewayMAC)
		p.mu.Unlock()
		t.P.MM.CopyOut(name, sa[:min(uint64(le.Uint32(h[8:])), 20)])
		le.PutUint32(h[8:], 20)
	}
	le.PutUint64(h[40:], 0)
	mflags := uint32(0)
	if len(rest) > 0 {
		mflags |= MSG_TRUNC
	}
	le.PutUint32(h[48:], mflags)
	t.P.MM.CopyOut(msg, h[:])
	return n
}
