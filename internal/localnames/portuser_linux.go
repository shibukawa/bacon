package localnames

import (
	"fmt"
	"net"
	"os/exec"
	"regexp"
	"slices"
)

var ssUser = regexp.MustCompile(`\("([^"]+)",pid=(\d+)`)

// portUsers names the processes that listen on the port of addr, like
// "nginx (PID 4085)". ss sees only the user's own processes.
func portUsers(network, addr string) []string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil
	}
	flags := "-Hltnp"
	if network == "udp" {
		flags = "-Hlunp"
	}
	out, _ := exec.Command("ss", flags, "sport = :"+port).Output()
	var users []string
	for _, m := range ssUser.FindAllStringSubmatch(string(out), -1) {
		if u := fmt.Sprintf("%s (PID %s)", m[1], m[2]); !slices.Contains(users, u) {
			users = append(users, u)
		}
	}
	return users
}
