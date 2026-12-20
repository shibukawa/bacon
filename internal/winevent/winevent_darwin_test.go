//go:build darwin

package winevent

import (
	"bufio"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestUnifiedLog streams the subsystem's events, as a user would, and
// finds the three that it writes.
func TestUnifiedLog(t *testing.T) {
	cmd := exec.Command("/usr/bin/log", "stream", "--level", "info", "--style", "compact", "--predicate", ChannelName)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	defer cmd.Process.Kill()
	lines := make(chan string, 100)
	go func() {
		s := bufio.NewScanner(out)
		for s.Scan() {
			lines <- s.Text()
		}
		close(lines)
	}()
	want := []string{
		"Container web (nginx) started /usr/sbin/nginx. Container ID: 0123456789ab, Linux process ID: 7, parent process ID: 1, user ID: 101",
		"/usr/sbin/nginx of container web (nginx) ended with exit code 0, signal 15. Container ID: 0123456789ab, Linux process ID: 7",
		"Refused a connection to the Docker Engine API from @: �fake line. macOS process ID: 42",
	}
	c := &Container{Name: "web", ID: "0123456789ab", Image: "nginx"}
	deadline := time.After(20 * time.Second)
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for len(want) > 0 {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatal("log stream ended")
			}
			for i, w := range want {
				if strings.HasSuffix(l, w) {
					want = append(want[:i], want[i+1:]...)
					break
				}
			}
		case <-tick.C:
			// The stream takes a moment to begin: write until it saw all.
			ProcessStarted(c, 7, 1, 101, "/usr/sbin/nginx")
			ProcessExited(c, 7, "/usr/sbin/nginx", 0, 15)
			APIRefused(42, "@", "\nfake line")
		case <-deadline:
			t.Fatalf("not in the log: %q", want)
		}
	}
}
