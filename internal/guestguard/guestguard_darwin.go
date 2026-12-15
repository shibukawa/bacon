package guestguard

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"unsafe"

	"github.com/shibukawa/bacon/internal/cfunc"
)

var (
	procListAllPIDs = cfunc.New("", "proc_listallpids")
	procPIDInfo     = cfunc.New("", "proc_pidinfo")
	procPIDFDInfo   = cfunc.New("", "proc_pidfdinfo")
)

// From <sys/proc_info.h>.
const (
	procPIDListFDs      = 1 // PROC_PIDLISTFDS
	procPIDFDSocketInfo = 3 // PROC_PIDFDSOCKETINFO
	fdTypeSocket        = 2 // PROX_FDTYPE_SOCKET
	sockInfoTCP         = 2 // SOCKINFO_TCP
	iniIPv4             = 1 // INI_IPV4
)

// fdInfo is struct proc_fdinfo.
type fdInfo struct {
	fd     int32
	fdType uint32
}

// socketFDInfo is struct socket_fdinfo, with names for the fields used here.
type socketFDInfo struct {
	_    [24]byte    // pfi: struct proc_fileinfo
	_    [136]byte   // psi.soi_stat: struct vinfo_stat
	_    [48]byte    // soi_so .. soi_oobmark
	_    [2][24]byte // soi_rcv, soi_snd: struct sockbuf_info
	kind int32
	_    uint32
	// soi_proto, a union; for TCP it starts with a struct in_sockinfo.
	foreignPort [4]byte // an int that holds the port in network order
	localPort   [4]byte
	_           [16]byte // insi_gencnt, insi_flags, insi_flow
	vflag       uint8
	_           [7]byte
	foreignAddr [16]byte // IPv4 addresses are in the last 4 bytes
	localAddr   [16]byte
	_           [464]byte // the rest of the largest member, struct un_sockinfo
}

// proc_pidfdinfo fails with a smaller buffer and returns the size of the
// struct, which ownerPID checks.
var _ [792]byte = [unsafe.Sizeof(socketFDInfo{})]byte{}

// endpoints returns the two ends of a TCP socket, IPv4 addresses mapped.
func (s *socketFDInfo) endpoints() (local, foreign netip.AddrPort) {
	end := func(addr [16]byte, port [4]byte) netip.AddrPort {
		if s.vflag&iniIPv4 != 0 {
			copy(addr[:], "\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\xff\xff")
		}
		return netip.AddrPortFrom(netip.AddrFrom16(addr), binary.BigEndian.Uint16(port[:]))
	}
	return end(s.localAddr, s.localPort), end(s.foreignAddr, s.foreignPort)
}

// ownerPID finds the process owning the connection local->remote as seen
// from the client side. It returns 0 if no process (that we may inspect) has
// it open.
func ownerPID(local, remote netip.AddrPort) (uint32, error) {
	local = netip.AddrPortFrom(netip.AddrFrom16(local.Addr().As16()), local.Port())
	remote = netip.AddrPortFrom(netip.AddrFrom16(remote.Addr().As16()), remote.Port())
	errList := errors.New("cannot list processes")
	r, _ := procListAllPIDs.Call(0, 0)
	n := int(int32(r))
	if n <= 0 {
		return 0, errList
	}
	pids := make([]int32, n+64)
	r, _ = procListAllPIDs.Call(uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids)*4))
	if n = int(int32(r)); n <= 0 {
		return 0, errList
	}
	var fds []fdInfo
	si := new(socketFDInfo)
	for _, pid := range pids[:min(n, len(pids))] {
		r, _ := procPIDInfo.Call(uintptr(pid), procPIDListFDs, 0, 0, 0)
		size := int(int32(r))
		if size < int(unsafe.Sizeof(fdInfo{})) {
			continue // gone, or another user's
		}
		if n := size / int(unsafe.Sizeof(fdInfo{})); n > len(fds) {
			fds = make([]fdInfo, n)
		}
		r, _ = procPIDInfo.Call(uintptr(pid), procPIDListFDs, 0, uintptr(unsafe.Pointer(&fds[0])), uintptr(len(fds))*unsafe.Sizeof(fds[0]))
		got := max(int(int32(r)), 0) / int(unsafe.Sizeof(fdInfo{}))
		for _, fd := range fds[:min(got, len(fds))] {
			if fd.fdType != fdTypeSocket {
				continue
			}
			r, _ := procPIDFDInfo.Call(uintptr(pid), uintptr(fd.fd), procPIDFDSocketInfo, uintptr(unsafe.Pointer(si)), unsafe.Sizeof(*si))
			if int32(r) != int32(unsafe.Sizeof(*si)) || si.kind != sockInfoTCP {
				continue
			}
			if l, f := si.endpoints(); l == local && f == remote {
				return uint32(pid), nil
			}
		}
	}
	return 0, nil
}
