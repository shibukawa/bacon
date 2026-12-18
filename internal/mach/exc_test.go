//go:build darwin && arm64

package mach

import (
	"syscall"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/mach/machtest"
)

// The stub ends by itself when the port bacon gave it dies, as it does when
// bacon ends.
func TestStubEndsWithBacon(t *testing.T) {
	s, err := StartStub(machtest.Stub(t))
	if err != nil {
		t.Fatal(err)
	}
	defer Deallocate(s.Task)
	DestroyPort(s.boot)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var ws syscall.WaitStatus
		if pid, _ := syscall.Wait4(s.PID, &ws, syscall.WNOHANG, nil); pid == s.PID {
			if !ws.Exited() || ws.ExitStatus() != 0 {
				t.Fatalf("stub ended with %v", ws)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	syscall.Kill(s.PID, syscall.SIGKILL)
	reap(s.PID)
	t.Fatal("the stub did not end")
}
