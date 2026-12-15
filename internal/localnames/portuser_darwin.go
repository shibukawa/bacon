package localnames

import (
	"fmt"
	"net"
	"os/exec"
	"slices"
	"strings"
)

// portUsers names the processes that listen on the port of addr, like
// "kiri (PID 4085)". lsof sees only the user's own processes, so a process
// of an administrator is missing.
func portUsers(network, addr string) []string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil
	}
	args := []string{"-nP", "-iTCP:" + port, "-sTCP:LISTEN", "-Fpc"}
	if network == "udp" {
		args = []string{"-nP", "-iUDP:" + port, "-Fpc"}
	}
	out, _ := exec.Command("/usr/sbin/lsof", args...).Output() // exit 1 when there is none
	var users []string
	pid := ""
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "p"):
			pid = line[1:]
		case strings.HasPrefix(line, "c") && pid != "":
			u := fmt.Sprintf("%s (PID %s)", line[1:], pid)
			if !slices.Contains(users, u) {
				users = append(users, u)
			}
		}
	}
	return users
}
