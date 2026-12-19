package container

import (
	"math"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/vm"
)

// TestCgroupCpuset runs testdata/cgroup with --cpuset-cpus 0-1: Go sizes
// GOMAXPROCS by the cpuset as by cpu.max.
func TestCgroupCpuset(t *testing.T) {
	if runtime.NumCPU() < 3 {
		t.Skip("needs 3 CPUs")
	}
	got := runGuestGoWith(t, "cgroup", func(s *Spec) {
		s.Limits = kernel.Limits{CPUQuota: 200000, CPUPeriod: 100000, Cpus: 0b11}
	})
	const want = `GOMAXPROCS=2 cpu.max="200000 100000" memory.max="max" pids.max="max"` + "\n"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestAffinity runs testdata/affinity: sched_setaffinity keeps a mask per
// thread within the cpuset.
func TestAffinity(t *testing.T) {
	if runtime.NumCPU() < 3 {
		t.Skip("needs 3 CPUs")
	}
	runGuestGoWith(t, "affinity", func(s *Spec) { s.Limits.Cpus = 0b11 })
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
			runGuestGoWith(t, "cpumax", func(s *Spec) {
				s.Limits.CPUQuota, s.Limits.CPUPeriod = tc.quota, 100000
				s.Cmd = []string{"/cpumax"}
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
	g := guestImage(t, "cpumax")
	store := g.store
	var out syncBuf
	spec := Spec{Image: g.im, Cmd: []string{"/cpumax"}, RAM: 256 << 20, MemFS: true, Stdout: &out, Stderr: &out,
		Limits: kernel.Limits{CPUQuota: 10000, CPUPeriod: 100000},
		Env:    []string{"SPIN=1h", "WANT_MIN=0", "WANT_MAX=1", "WANT_THROTTLED=1"}}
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
	// On a busy machine (a CI runner) a share can stray for a while: one
	// second of a few within the bounds will do. Without the limit that is
	// looked at, none is.
	within := func(what string, lo, hi float64) {
		t.Helper()
		var got []float64
		for range 5 {
			s := share(time.Second)
			if s >= lo && s <= hi {
				return
			}
			got = append(got, s)
		}
		t.Errorf("%s it used %.2f, want %.2f to %.2f", what, got, lo, hi)
	}
	// Where guest code runs in another process (the stub, ptrace,
	// systrap), stopping its threads takes longer, and on a shared CI
	// runner (Windows ARM64) the shares stray further: wider bounds there.
	lim := struct {
		tenth, none, lo4, hi4 float64
	}{0.2, 0.8, 0.25, 0.55}
	if b, _ := vm.Selected(); b == "stub" || b == "ptrace" || b == "systrap" {
		lim.tenth, lim.none, lim.lo4, lim.hi4 = 0.35, 0.5, 0.2, 0.7
	}
	time.Sleep(300 * time.Millisecond)
	within("at 0.1 CPUs", 0, lim.tenth)
	// A pause that waited for the next period (of 100 ms) would take about
	// 63 ms each time, as the next one comes 37 ms after it. A single one may
	// take as long on a busy machine: the median counts.
	var pauses []time.Duration
	for i := 0; i < 5; i++ {
		start := time.Now()
		if err := k.Pause(); err != nil {
			t.Fatal(err)
		}
		pauses = append(pauses, time.Since(start))
		k.Unpause()
		time.Sleep(37 * time.Millisecond)
	}
	if s := slices.Sorted(slices.Values(pauses)); s[len(s)/2] > 50*time.Millisecond {
		t.Errorf("pauses took %v", pauses)
	}
	nid := testID()
	ck, err := checkpointCopy(c, store, nid)
	if err != nil {
		t.Fatal(err)
	}
	if f := ckFile(store, nid, ck); f != nil {
		f.Close() // the store is the test's own
	}
	k.SetLimits(kernel.Limits{})
	within("without a limit", lim.none, math.Inf(1))
	k.SetLimits(kernel.Limits{CPUQuota: 40000, CPUPeriod: 100000})
	time.Sleep(200 * time.Millisecond)
	within("at 0.4 CPUs", lim.lo4, lim.hi4)
	k.SetLimits(kernel.Limits{CPUQuota: 1000, CPUPeriod: 1000000})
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
