package guestguard

/*
#include <libproc.h>
#include <stdlib.h>
#include <string.h>
#include <sys/proc_info.h>
#include <netinet/in.h>
#include <arpa/inet.h>

// tct_tcp_owner returns the process that has a TCP socket from local to
// remote open (ports in host order, addresses as 16 bytes, IPv4 mapped), 0 if
// none is visible to us, -1 on error.
static int tct_tcp_owner(int lport, const unsigned char *laddr, int rport, const unsigned char *raddr) {
	int n = proc_listallpids(NULL, 0);
	if (n <= 0) return -1;
	n += 64;
	pid_t *pids = calloc(n, sizeof(pid_t));
	if (!pids) return -1;
	n = proc_listallpids(pids, n * sizeof(pid_t));
	int found = 0;
	for (int i = 0; i < n && !found; i++) {
		pid_t pid = pids[i];
		int sz = proc_pidinfo(pid, PROC_PIDLISTFDS, 0, NULL, 0);
		if (sz <= 0) continue; // gone, or another user's
		struct proc_fdinfo *fds = malloc(sz);
		if (!fds) continue;
		sz = proc_pidinfo(pid, PROC_PIDLISTFDS, 0, fds, sz);
		for (int j = 0; j < sz / (int)PROC_PIDLISTFD_SIZE; j++) {
			if (fds[j].proc_fdtype != PROX_FDTYPE_SOCKET) continue;
			struct socket_fdinfo si;
			if (proc_pidfdinfo(pid, fds[j].proc_fd, PROC_PIDFDSOCKETINFO, &si, sizeof si) != sizeof si) continue;
			if (si.psi.soi_kind != SOCKINFO_TCP) continue;
			struct in_sockinfo *in = &si.psi.soi_proto.pri_tcp.tcpsi_ini;
			if (ntohs(in->insi_lport) != lport || ntohs(in->insi_fport) != rport) continue;
			unsigned char l[16], r[16];
			if (in->insi_vflag & INI_IPV4) {
				static const unsigned char mapped[12] = {0,0,0,0,0,0,0,0,0,0,0xff,0xff};
				memcpy(l, mapped, 12); memcpy(l + 12, &in->insi_laddr.ina_46.i46a_addr4, 4);
				memcpy(r, mapped, 12); memcpy(r + 12, &in->insi_faddr.ina_46.i46a_addr4, 4);
			} else {
				memcpy(l, &in->insi_laddr.ina_6, 16);
				memcpy(r, &in->insi_faddr.ina_6, 16);
			}
			if (memcmp(l, laddr, 16) == 0 && memcmp(r, raddr, 16) == 0) {
				found = pid;
				break;
			}
		}
		free(fds);
	}
	free(pids);
	return found;
}

*/
import "C"

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	"github.com/shibukawa/tct/internal/hostos"
)

// Supported reports whether Listener can tell containers from other
// clients on this OS; where it cannot, it refuses every connection.
const Supported = true

// A process that runs containers has a file named "<pid>-<start time>" in
// markDir. The start time makes stale files of ended processes harmless,
// so they are only removed on the way. Processes of other users cannot be
// inspected at all, so their connections are refused (ownerPID finds no
// owner); a per-user directory is enough.
var markDir = filepath.Join(os.TempDir(), "tct-marks")

func markName(pid uint32, start uint64) string {
	return filepath.Join(markDir, fmt.Sprintf("%d-%d", pid, start))
}

func startTime(pid uint32) uint64 { return hostos.ProcessStartTime(pid) }

// MarkProcess records that this process runs containers. It must succeed
// before a guest opens a host connection. The mark lasts until the process exits.
var MarkProcess = sync.OnceValue(func() error {
	pid := uint32(os.Getpid())
	start := startTime(pid)
	if start == 0 {
		return errors.New("mark container process: cannot read own start time")
	}
	if err := os.MkdirAll(markDir, 0o700); err != nil {
		return fmt.Errorf("mark container process: %w", err)
	}
	if err := os.WriteFile(markName(pid, start), nil, 0o600); err != nil {
		return fmt.Errorf("mark container process: %w", err)
	}
	removeStaleMarks()
	return nil
})

func removeStaleMarks() {
	ents, _ := os.ReadDir(markDir)
	for _, e := range ents {
		p, s, ok := strings.Cut(e.Name(), "-")
		pid, err1 := strconv.ParseUint(p, 10, 32)
		start, err2 := strconv.ParseUint(s, 10, 64)
		if ok && err1 == nil && err2 == nil && startTime(uint32(pid)) != start {
			os.Remove(filepath.Join(markDir, e.Name()))
		}
	}
}

// ownerPID finds the process owning the connection local->remote as seen
// from the client side. It returns 0 if no process (that we may inspect) has
// it open.
func ownerPID(local, remote netip.AddrPort) (uint32, error) {
	l, r := local.Addr().As16(), remote.Addr().As16()
	pid := C.tct_tcp_owner(C.int(local.Port()), (*C.uchar)(unsafe.Pointer(&l[0])), C.int(remote.Port()), (*C.uchar)(unsafe.Pointer(&r[0])))
	if pid < 0 {
		return 0, errors.New("cannot list processes")
	}
	return uint32(pid), nil
}

// process names a process by ID and start time, which together cannot be
// reused.
type process struct {
	pid   uint32
	start uint64
}

func openProcess(pid uint32) (*process, error) {
	start := startTime(pid)
	if start == 0 {
		return nil, errors.New("no such process")
	}
	return &process{pid, start}, nil
}

func (p *process) close() {}

func (p *process) runsContainers() bool {
	_, err := os.Stat(markName(p.pid, p.start))
	return !errors.Is(err, os.ErrNotExist)
}

// ended reports whether the process is gone (or another took its ID).
func (p *process) ended() bool { return startTime(p.pid) != p.start }
