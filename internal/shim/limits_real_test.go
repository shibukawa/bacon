package shim

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/whptest"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// TestRealLimits changes the CPU limits, the cpuset and the limit of
// processes of a running container (docker update): its cgroup shows them,
// and processes beyond the new limit fail to start.
func TestRealLimits(t *testing.T) {
	whptest.Need(t)
	store, im := realImage(t, "keepfs")
	t.Setenv(roleEnv, "real")
	s, err := Launch(store.Root, strings.Repeat("l", 64), false, Label{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var out lockedBuffer
	p, err := s.Start(container.Spec{Image: im, Cmd: []string{"/keepfs", "wait", "/ready"}, RAM: 256 << 20, Stdout: &out, Stderr: &out}, false)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); out.String() == ""; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no output")
		}
	}
	exec := func(argv ...string) string {
		t.Helper()
		var out lockedBuffer
		p, err := s.Exec(container.ExecSpec{Argv: argv, Stdout: &out, Stderr: &out})
		if err != nil {
			t.Fatal(err)
		}
		result(t, p)
		return strings.TrimSpace(out.String())
	}
	// SetLimits does not wait for the container: look until it shows them.
	await := func(file, want string) {
		t.Helper()
		got := ""
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if got = exec("/keepfs", "cat", "/sys/fs/cgroup/"+file); got == want {
				return
			}
		}
		t.Errorf("%s: %q, want %q", file, got, want)
	}
	await("cpu.max", "max 100000")
	if got := exec("/keepfs", "spawn", "3"); got != "started 3" {
		t.Errorf("without a limit: %q", got)
	}
	s.SetLimits(kernel.Limits{CPUQuota: 50000, CPUPeriod: 100000, Cpus: 1, Pids: 1000})
	await("cpu.max", "50000 100000")
	await("cpuset.cpus", "0")
	await("pids.max", "1000")
	// Room for the exec and a few more: each Go program has some threads.
	var n int
	fmt.Sscan(exec("/keepfs", "cat", "/sys/fs/cgroup/pids.current"), &n)
	s.SetLimits(kernel.Limits{Pids: int64(n + 20)})
	await("pids.max", fmt.Sprint(n+20))
	if got := exec("/keepfs", "spawn", "30"); !strings.Contains(got, "resource temporarily unavailable") {
		t.Errorf("30 processes with a limit of %d: %q", n+20, got)
	}
	s.Kill()
	result(t, p)
}
