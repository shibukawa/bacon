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
	"net/netip"
	"unsafe"
)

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
