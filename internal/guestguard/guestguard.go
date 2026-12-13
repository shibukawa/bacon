//go:build windows

// Package guestguard keeps containers away from the Docker Engine API.
//
// Guest sockets are host sockets of the tct process that runs the container,
// and host.docker.internal maps to the host's loopback address, so a container
// could otherwise reach the unauthenticated API and start a container with any
// host directory mounted. A process marks itself with a named event before a
// guest connects to the host, and the API listener drops connections owned by such a process.
// Checking the peer rather than the destination also covers containers of
// other tct processes and APIs bound to a non-loopback address.
package guestguard

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/shibukawa/tct/internal/winevent"
)

func markerName(pid uint32) (*uint16, error) {
	return windows.UTF16PtrFromString(fmt.Sprintf(`Global\tct-runs-containers-%d`, pid))
}

// MarkProcess records that this process runs containers. It must succeed
// before a guest opens a host connection. The mark lasts until the process exits.
var MarkProcess = sync.OnceValue(func() error {
	name, err := markerName(uint32(os.Getpid()))
	if err != nil {
		return err
	}
	// The handle is deliberately kept open for the life of the process.
	h, err := windows.CreateEvent(nil, 1, 0, name)
	if h == 0 {
		return fmt.Errorf("mark container process: %w", err)
	}
	return nil
})

// runsContainers reports whether pid is marked. Only a definite "no such
// event" counts as unmarked: an elevated tct's event yields access denied.
func runsContainers(pid uint32) bool {
	name, err := markerName(pid)
	if err != nil {
		return true
	}
	h, err := windows.OpenEvent(windows.SYNCHRONIZE, false, name)
	if err == nil {
		windows.CloseHandle(h)
		return true
	}
	return !errors.Is(err, windows.ERROR_FILE_NOT_FOUND)
}

// Listener wraps ln so that Accept drops connections made by containers.
// Rejections are reported to log once per process.
func Listener(ln net.Listener, log io.Writer) net.Listener {
	return &listener{Listener: ln, log: log, seen: map[uint32]bool{}}
}

type listener struct {
	net.Listener
	log  io.Writer
	mu   sync.Mutex
	seen map[uint32]bool
}

func (l *listener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		pid, err := checkPeer(c)
		if err == nil {
			return c, nil
		}
		c.Close()
		l.mu.Lock()
		if !l.seen[pid] {
			l.seen[pid] = true
			fmt.Fprintf(l.log, "tct: refused API connection from %s: %v\n", c.RemoteAddr(), err)
			winevent.APIRefused(pid, c.RemoteAddr().String(), err.Error())
		}
		l.mu.Unlock()
	}
}

// checkPeer returns an error if c must be refused. A peer on this machine
// whose process cannot be determined is refused too: a guest could otherwise
// send a request and close its socket before the lookup.
func checkPeer(c net.Conn) (uint32, error) {
	local, ok1 := addrPort(c.LocalAddr())
	remote, ok2 := addrPort(c.RemoteAddr())
	if !ok1 || !ok2 {
		return 0, errors.New("unknown peer address")
	}
	same, err := onThisHost(local.Addr(), remote.Addr())
	if err != nil {
		return 0, err
	}
	if !same {
		return 0, nil
	}
	return checkOwner(remote, local)
}

// checkOwner checks the process that owns the open connection local->remote.
func checkOwner(local, remote netip.AddrPort) (uint32, error) {
	pid, err := ownerPID(local, remote)
	if err != nil {
		return 0, err
	}
	if pid == 0 {
		return 0, errors.New("cannot determine the connecting process")
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return pid, fmt.Errorf("cannot open process %d: %w", pid, err)
	}
	defer windows.CloseHandle(h)
	// While h is open the ID cannot be reused, so if the process still owns
	// the connection, h is the right one.
	if again, err := ownerPID(local, remote); err != nil || again != pid {
		return pid, errors.New("the connecting process closed the connection")
	}
	if runsContainers(pid) {
		return pid, fmt.Errorf("process %d runs containers", pid)
	}
	// The mark disappears when the process ends, so its absence only counts
	// if the process is not ending. The exit code is set before the handles
	// of a process are closed.
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil || code != stillActive {
		return pid, fmt.Errorf("process %d has ended", pid)
	}
	return pid, nil
}

const stillActive = 259 // STILL_ACTIVE

func addrPort(a net.Addr) (netip.AddrPort, bool) {
	t, ok := a.(*net.TCPAddr)
	if !ok {
		return netip.AddrPort{}, false
	}
	ap := t.AddrPort()
	return netip.AddrPortFrom(ap.Addr().Unmap().WithZone(""), ap.Port()), true
}

func onThisHost(local, remote netip.Addr) (bool, error) {
	if remote.IsLoopback() || remote == local {
		return true, nil
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false, err
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			if ip, ok := netip.AddrFromSlice(n.IP); ok && ip.Unmap() == remote {
				return true, nil
			}
		}
	}
	return false, nil
}

var procGetExtendedTcpTable = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")

const tcpTableOwnerPIDConnections = 4 // TCP_TABLE_OWNER_PID_CONNECTIONS

// ownerPID finds the process owning the connection local->remote as seen from
// the client side. It returns 0 if the client does not have it open any more.
func ownerPID(local, remote netip.AddrPort) (uint32, error) {
	// A dual-stack socket may be listed in the IPv6 table with mapped addresses.
	for _, family := range []uint32{windows.AF_INET, windows.AF_INET6} {
		b, err := tcpTable(family)
		if err != nil {
			return 0, err
		}
		if pid := findOwner(b, family == windows.AF_INET6, local, remote); pid != 0 {
			return pid, nil
		}
	}
	return 0, nil
}

func tcpTable(family uint32) ([]byte, error) {
	size := uint32(16 << 10)
	for range 10 {
		b := make([]byte, size)
		r, _, _ := procGetExtendedTcpTable.Call(uintptr(unsafe.Pointer(&b[0])),
			uintptr(unsafe.Pointer(&size)), 0, uintptr(family), tcpTableOwnerPIDConnections, 0)
		switch windows.Errno(r) {
		case windows.ERROR_SUCCESS:
			return b, nil
		case windows.ERROR_INSUFFICIENT_BUFFER:
			size += 4 << 10 // the table may grow between calls
		default:
			return nil, fmt.Errorf("GetExtendedTcpTable: %w", windows.Errno(r))
		}
	}
	return nil, errors.New("GetExtendedTcpTable: table keeps growing")
}

// findOwner searches a MIB_TCPTABLE_OWNER_PID or MIB_TCP6TABLE_OWNER_PID.
func findOwner(b []byte, v6 bool, local, remote netip.AddrPort) uint32 {
	// v4 row: state, laddr, lport, raddr, rport, pid
	// v6 row: laddr[16], lscope, lport, raddr[16], rscope, rport, state, pid
	const established = 5 // MIB_TCP_STATE_ESTAB
	row, alen, st, la, lp, ra, rp, pid := 24, 4, 0, 4, 8, 12, 16, 20
	if v6 {
		row, alen, st, la, lp, ra, rp, pid = 56, 16, 48, 0, 20, 24, 44, 52
	}
	at := func(r []byte, a, p int) netip.AddrPort {
		ip, _ := netip.AddrFromSlice(r[a : a+alen])
		return netip.AddrPortFrom(ip.Unmap(), binary.BigEndian.Uint16(r[p:]))
	}
	n := int(binary.LittleEndian.Uint32(b))
	for b = b[4:]; n > 0 && len(b) >= row; n, b = n-1, b[row:] {
		if binary.LittleEndian.Uint32(b[st:]) == established && at(b, la, lp) == local && at(b, ra, rp) == remote {
			return binary.LittleEndian.Uint32(b[pid:])
		}
	}
	return 0
}
