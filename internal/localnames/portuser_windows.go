package localnames

import (
	"fmt"
	"net"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// portUsers names the processes that listen on addr or on the same port of
// all addresses, like "kiri-win.exe (PID 4085)".
func portUsers(network, addr string) []string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil
	}
	proto := "TCP"
	if network == "udp" {
		proto = "UDP"
	}
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return nil
	}
	cmd := exec.Command(filepath.Join(dir, "netstat.exe"), "-ano", "-p", proto)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, _ := cmd.Output()
	var users []string
	for _, line := range strings.Split(string(out), "\n") {
		// TCP  127.0.0.2:80  0.0.0.0:0  LISTENING  1234; UDP has no state.
		f := strings.Fields(line)
		if len(f) < 4 || f[0] != proto {
			continue
		}
		h, p, err := net.SplitHostPort(f[1])
		if err != nil || p != port || h != host && h != "0.0.0.0" && h != "::" {
			continue
		}
		// Listening TCP sockets have no other end; the state is in the
		// language of Windows.
		if proto == "TCP" && f[2] != "0.0.0.0:0" && f[2] != "[::]:0" {
			continue
		}
		pid, err := strconv.ParseUint(f[len(f)-1], 10, 32)
		if err != nil {
			continue
		}
		u := fmt.Sprintf("%s (PID %d)", processName(uint32(pid)), pid)
		if !slices.Contains(users, u) {
			users = append(users, u)
		}
	}
	return users
}

// processName returns the file name of the program of a process, or "a
// program" if this process may not see it.
func processName(pid uint32) string {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		if pid == 4 {
			return "System"
		}
		return "a program"
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, windows.MAX_LONG_PATH)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		return "a program"
	}
	return filepath.Base(windows.UTF16ToString(buf[:size]))
}
