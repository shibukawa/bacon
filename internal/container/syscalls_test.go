package container

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/vfs"
)

// TestSyscalls runs the checks of testdata/syscalls, each in a container of
// its own.
func TestSyscalls(t *testing.T) {
	g := guestImage(t, "syscalls")
	for _, tt := range []struct {
		name   string
		change func(*Spec)
	}{
		{"flock", nil},
		{"fcntl", nil},
		{"pdeathsig", nil},
		{"subreaper", nil},
		{"pidfd", nil},
		{"robust", nil},
		{"seccomp", func(s *Spec) { c, _ := kernel.ContainerCaps(true, nil, nil); s.Caps = &c }},
		{"sysvmsg", nil},
		{"sem", nil},
		{"mqueue", nil},
		{"splice", nil},
		{"processvm", nil},
		{"cputimers", nil},
		{"sched", nil},
		{"seqpacket", nil},
		{"sockopt", nil},
		{"mmsg", nil},
		{"multicast", nil},
		{"reuseport", nil},
		{"cgroup", func(s *Spec) { s.Limits = kernel.Limits{Memory: 256 << 20, CPUQuota: 150000, Pids: 40} }},
		{"throttle", func(s *Spec) { s.Limits = kernel.Limits{CPUQuota: 50000} }},
		{"ptrace", nil},
		{"fallocate", func(s *Spec) { s.MemFS = false }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			runGuest(t, g, []string{"/syscalls", tt.name}, tt.change)
		})
	}
}

// TestCheckpointSyscalls checkpoints a program with locks, queues, filters
// and timers; the copy checks that they are all there.
//
// Its timers go by CPU time, which on a busy host includes what the host
// takes away from the thread (as in TestCPUTimers): they can go off before
// the copy looks. Only then does it run again.
func TestCheckpointSyscalls(t *testing.T) {
	g := guestImage(t, "syscalls")
	const tries = 3
	for i := 1; ; i++ {
		code, out, before := checkpointSyscalls(t, g)
		if code == 0 && strings.TrimSpace(out) == "ok" {
			return
		}
		if !strings.Contains(out, "CPU timers went off early") || i == tries {
			t.Fatalf("try %d: exit code %d, output %q, before the checkpoint %q", i, code, out, before)
		}
		t.Logf("try %d: %q", i, out)
	}
}

// checkpointSyscalls runs the program, checkpoints it and has the copy
// check; it returns the copy's exit code and output, and the output before.
func checkpointSyscalls(t *testing.T, g guest) (int, string, string) {
	t.Helper()
	var out, out2 syncBuf
	caps, _ := kernel.ContainerCaps(true, nil, nil)
	spec := Spec{Image: g.im, Cmd: []string{"/syscalls", "checkpoint"}, RAM: 256 << 20, MemFS: true, Caps: &caps, Stdout: &out, Stderr: &out}
	c, err := Create(g.store, testID(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Remove()
	defer c.Close()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	w := vfs.Walker{Root: c.Root}
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		if _, err := w.Lookup(c.Root, "/ready", true); err == nil {
			break
		} else if time.Now().After(end) || !c.K.Running() {
			t.Fatalf("the program is not ready: %v, output %q", err, out.String())
		}
	}
	nid := testID()
	ck, err := checkpointCopy(c, g.store, nid)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	spec.Stdout, spec.Stderr = &out2, &out2
	r, err := Restore(g.store, nid, spec, ckFile(g.store, nid, ck))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Remove()
	defer r.Close()
	if err := r.K.WriteFile("/go", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() { done <- r.Wait() }()
	select {
	case code := <-done:
		return code, out2.String(), out.String()
	case <-time.After(time.Minute):
		t.Fatalf("still running after a minute, output %q", out2.String())
	}
	return 0, "", ""
}

// TestBindMeta checks that a second container finds the modes, owners, times
// and links that the first one made in a bind mount.
func TestBindMeta(t *testing.T) {
	g := guestImage(t, "syscalls")
	base := t.TempDir()
	dir := filepath.Join(base, "d")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bind", "bind2"} {
		runGuest(t, g, []string{"/syscalls", name}, func(s *Spec) {
			s.Binds, s.Env = []Bind{{Host: dir, Guest: "/d"}}, []string{"HOST_OS=" + runtime.GOOS}
		})
	}
	if ents, _ := os.ReadDir(base); len(ents) != 1 {
		t.Errorf("files outside of the mount: %v", ents)
	}
}
