package container

import (
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/kernel"

	"github.com/shibukawa/bacon/internal/vm"
)

// TestCgroup runs testdata/cgroup: the cgroup of a container shows its
// memory and CPU limits, Go sizes GOMAXPROCS by cpu.max, and a cpuset is
// what sched_getaffinity returns.
func TestCgroup(t *testing.T) {
	n := runtime.NumCPU()
	if n < 3 {
		t.Skip("needs 3 CPUs")
	}
	t.Run("cpus", func(t *testing.T) {
		runGuestGo(t, "cgroup", func(s *Spec) {
			s.RAM, s.CPUQuota, s.CPUPeriod = 512<<20, 300000, 100000
			s.Env = []string{"WANT_MEM=536870912", "WANT_CPU_MAX=300000 100000", "WANT_PROCS=3", "WANT_AFFINITY=" + strconv.Itoa(n)}
		})
	})
	t.Run("cpuset", func(t *testing.T) {
		runGuestGo(t, "cgroup", func(s *Spec) {
			s.CpusetCpus = "0-1"
			s.Env = []string{"WANT_MEM=268435456", "WANT_CPU_MAX=max 100000", "WANT_PROCS=2", "WANT_AFFINITY=2"}
		})
	})
}

// TestAffinity runs testdata/affinity: sched_setaffinity keeps a mask per
// thread within the cpuset.
func TestAffinity(t *testing.T) {
	if runtime.NumCPU() < 3 {
		t.Skip("needs 3 CPUs")
	}
	runGuestGo(t, "affinity", func(s *Spec) { s.CpusetCpus = "0-1" })
}

// TestCPUMax runs testdata/cpumax: a container with --cpus 0.5 that spins
// gets half of a CPU, by its own cpu.stat and by the CPU time of the host
// process, and is throttled; without a limit it gets a whole one.
func TestCPUMax(t *testing.T) {
	for _, tc := range []struct {
		name           string
		quota          int64
		env            []string
		hostLo, hostHi float64
	}{
		{"half", 50000, []string{"WANT_MIN=0.4", "WANT_MAX=0.6", "WANT_THROTTLED=1"}, 0.3, 0.75},
		// Without a quota the guest checks that it got a CPU; what this
		// process gets depends on the load of the machine.
		{"none", 0, []string{"WANT_MIN=0.85", "WANT_MAX=1.2", "WANT_THROTTLED=0"}, 0, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var start time.Time
			var before time.Duration
			runGuestGo(t, "cpumax", func(s *Spec) {
				s.CPUQuota, s.CPUPeriod = tc.quota, 100000
				s.Env = append([]string{"SPIN=3s"}, tc.env...)
				start, before = time.Now(), hostCPU()
			})
			share := float64(hostCPU()-before) / float64(time.Since(start))
			t.Logf("host CPU: %.2f of a CPU", share)
			if b, _ := vm.Selected(); b == "stub" || b == "ptrace" || b == "systrap" {
				t.Logf("guest code runs in another process (%s): its CPU time is not this one's", b)
				return
			}
			if share < tc.hostLo || share > tc.hostHi {
				t.Errorf("the host process used %.2f of a CPU, want %.2f to %.2f", share, tc.hostLo, tc.hostHi)
			}
		})
	}
}

// TestCPUMaxLive throttles a spinning container hard and pauses it,
// checkpoints it (both freeze its threads, some of which wait for the next
// period), lifts the limit while it runs, sets one again, and kills it with
// SIGKILL: none of that waits for the throttling.
func TestCPUMaxLive(t *testing.T) {
	store, im := guestGoImage(t, "cpumax")
	var out syncBuf
	spec := Spec{Image: im, Cmd: []string{"/cpumax"}, RAM: 256 << 20, MemFS: true, Stdout: &out, Stderr: &out,
		CPUQuota: 10000, CPUPeriod: 100000,
		Env: []string{"SPIN=1h", "WANT_MIN=0", "WANT_MAX=1", "WANT_THROTTLED=1"}}
	c, err := Create(store, testID(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Remove()
	defer c.Close()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	k := c.K
	share := func(d time.Duration) float64 {
		u0, t0 := k.Usage(), time.Now()
		time.Sleep(d)
		u1 := k.Usage()
		return float64(u1.UserNs+u1.SysNs-u0.UserNs-u0.SysNs) / float64(time.Since(t0))
	}
	time.Sleep(300 * time.Millisecond)
	if s := share(time.Second); s > 0.2 {
		t.Errorf("at 0.1 CPUs it used %.2f", s)
	}
	for i := 0; i < 5; i++ {
		start := time.Now()
		if err := k.Pause(); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d > 50*time.Millisecond {
			t.Errorf("pause took %v", d)
		}
		k.Resume()
		time.Sleep(37 * time.Millisecond)
	}
	nid := testID()
	ck, err := checkpointCopy(c, store, nid)
	if err != nil {
		t.Fatal(err)
	}
	if f := ckFile(store, nid, ck); f != nil {
		f.Close() // the store is the test's own
	}
	k.SetCPULimits(kernel.CPULimits{})
	if s := share(time.Second); s < 0.8 {
		t.Errorf("without a limit it used %.2f", s)
	}
	k.SetCPULimits(kernel.CPULimits{Quota: 20000, Period: 50000})
	time.Sleep(200 * time.Millisecond)
	if s := share(time.Second); s < 0.25 || s > 0.55 {
		t.Errorf("at 0.4 CPUs it used %.2f", s)
	}
	k.SetCPULimits(kernel.CPULimits{Quota: 1000, Period: 1000000})
	time.Sleep(200 * time.Millisecond)
	start := time.Now()
	k.Signal(c.Init.PID, 9)
	if code := c.Wait(); code != 128+9 {
		t.Errorf("exit code %d, output %q", code, out.String())
	}
	if d := time.Since(start); d > 300*time.Millisecond {
		t.Errorf("SIGKILL took %v", d)
	}
}
