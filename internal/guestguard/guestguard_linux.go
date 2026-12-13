package guestguard

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ownerPID finds the process owning the connection local->remote as seen
// from the client side. It returns 0 if no process (that we may inspect) has
// it open: the socket's inode comes from /proc/net/tcp{,6}, its owner from
// the file descriptors in /proc, of which only this user's can be read.
func ownerPID(local, remote netip.AddrPort) (uint32, error) {
	inode, err := socketInode(local, remote)
	if err != nil || inode == "" {
		return 0, err
	}
	link := "socket:[" + inode + "]"
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return 0, errors.New("cannot list processes")
	}
	for _, p := range procs {
		pid, err := strconv.ParseUint(p.Name(), 10, 32)
		if err != nil {
			continue
		}
		dir := filepath.Join("/proc", p.Name(), "fd")
		fds, err := os.ReadDir(dir)
		if err != nil {
			continue // gone, or another user's
		}
		for _, fd := range fds {
			if l, err := os.Readlink(filepath.Join(dir, fd.Name())); err == nil && l == link {
				return uint32(pid), nil
			}
		}
	}
	return 0, nil
}

// socketInode returns the inode of the TCP socket from local to remote, ""
// if there is none.
func socketInode(local, remote netip.AddrPort) (string, error) {
	found := false
	for _, name := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		f, err := os.Open(name)
		if err != nil {
			continue
		}
		found = true
		s := bufio.NewScanner(f)
		s.Scan() // header
		for s.Scan() {
			fl := strings.Fields(s.Text())
			if len(fl) < 10 {
				continue
			}
			l, ok1 := parseAddr(fl[1])
			r, ok2 := parseAddr(fl[2])
			if ok1 && ok2 && l == unmap(local) && r == unmap(remote) {
				f.Close()
				return fl[9], nil
			}
		}
		f.Close()
	}
	if !found {
		return "", errors.New("cannot read /proc/net/tcp")
	}
	return "", nil
}

func unmap(a netip.AddrPort) netip.AddrPort { return netip.AddrPortFrom(a.Addr().Unmap(), a.Port()) }

// parseAddr parses an address of /proc/net/tcp: the address as 32-bit words
// in host byte order, in hex, then ':' and the port in hex.
func parseAddr(s string) (netip.AddrPort, bool) {
	a, p, ok := strings.Cut(s, ":")
	port, err := strconv.ParseUint(p, 16, 16)
	if !ok || err != nil {
		return netip.AddrPort{}, false
	}
	raw, err := hex.DecodeString(a)
	if err != nil || len(raw) != 4 && len(raw) != 16 {
		return netip.AddrPort{}, false
	}
	b := make([]byte, len(raw))
	for i := 0; i < len(raw); i += 4 {
		binary.BigEndian.PutUint32(b[i:], binary.NativeEndian.Uint32(raw[i:]))
	}
	ip, _ := netip.AddrFromSlice(b)
	return netip.AddrPortFrom(ip.Unmap(), uint16(port)), true
}
