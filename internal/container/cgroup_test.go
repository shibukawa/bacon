package container

import (
	"runtime"
	"strconv"
	"testing"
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
