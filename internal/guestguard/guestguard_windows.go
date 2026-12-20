package guestguard

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/shibukawa/bacon/internal/lockdown"
)

// Supported reports whether Listener can tell containers from other
// clients on this OS; where it cannot, it refuses every connection.
const Supported = true

func markerName(pid uint32) (*uint16, error) {
	return windows.UTF16PtrFromString(fmt.Sprintf(`Global\bacon-runs-containers-%d`, pid))
}

// MarkProcess records that this process runs containers. It must succeed
// before a guest opens a host connection. The mark lasts until the process exits.
var MarkProcess = sync.OnceValue(func() error {
	if lockdown.Confined() {
		return nil // it may not, and the server did it (MarkChild)
	}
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

// MarkChild does MarkProcess for a process that was started confined (package
// lockdown), right after its start. The mark lasts until release is called and
// the process has ended, so one that a guest took over cannot drop it.
func MarkChild(pid int) (release func(), err error) {
	name, err := markerName(uint32(pid))
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateEvent(nil, 1, 0, name)
	if h == 0 {
		return nil, fmt.Errorf("mark container process: %w", err)
	}
	// One for the process too: it may outlive the server by a little.
	if p, err := windows.OpenProcess(windows.PROCESS_DUP_HANDLE, false, uint32(pid)); err == nil {
		var theirs windows.Handle
		windows.DuplicateHandle(windows.CurrentProcess(), h, p, &theirs, 0, false, windows.DUPLICATE_SAME_ACCESS)
		windows.CloseHandle(p)
	}
	return sync.OnceFunc(func() { windows.CloseHandle(h) }), nil
}

// process pins a process: while it is open, its ID is not reused.
type process struct {
	pid uint32
	h   windows.Handle
}

func openProcess(pid uint32) (*process, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return nil, err
	}
	return &process{pid, h}, nil
}

func (p *process) close() { windows.CloseHandle(p.h) }

func (p *process) runsContainers() bool { return runsContainers(p.pid) }

// ended reports whether the process is ending: the exit code is set before
// its handles (and so its mark) are closed.
func (p *process) ended() bool {
	const stillActive = 259 // STILL_ACTIVE
	var code uint32
	return windows.GetExitCodeProcess(p.h, &code) != nil || code != stillActive
}

// runsContainers reports whether pid is marked. Only a definite "no such
// event" counts as unmarked: an elevated bacon's event yields access denied.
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
