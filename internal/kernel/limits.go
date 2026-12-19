package kernel

// rlimitNames are the resources of setrlimit(2) by the names of docker run
// --ulimit, in the order of their numbers.
var rlimitNames = []string{"cpu", "fsize", "data", "stack", "core", "rss", "nproc", "nofile",
	"memlock", "as", "locks", "sigpending", "msgqueue", "nice", "rtprio", "rttime"}

// RlimitByName returns the number of a resource named as by docker run
// --ulimit (nofile, nproc, ...).
func RlimitByName(name string) (int, bool) {
	for i, n := range rlimitNames {
		if n == name {
			return i, true
		}
	}
	return 0, false
}

// mayAddTask reports whether another thread or process stays within
// PidsLimit.
func (k *Kernel) mayAddTask() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.PidsLimit <= 0 || len(k.threads) < k.PidsLimit
}

// pidsLimit is PidsLimit, which SetPidsLimit may change at any time.
func (k *Kernel) pidsLimit() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.PidsLimit
}

// SetPidsLimit changes PidsLimit of a running container (docker update
// --pids-limit). Tasks beyond a lower limit stay; only new ones fail.
func (k *Kernel) SetPidsLimit(n int) {
	k.mu.Lock()
	k.PidsLimit = n
	k.mu.Unlock()
}

// SetCPULimits changes CPU of a running container (docker update --cpus,
// --cpu-quota, --cpu-period, --cpuset-cpus).
func (k *Kernel) SetCPULimits(l CPULimits) {
	k.cpuMu.Lock()
	k.CPU = l
	k.cpuMu.Unlock()
	k.cpuLimitsChanged() // the throttle (cpumax.go)
}

// cpuLimits is CPU, which SetCPULimits may change at any time.
func (k *Kernel) cpuLimits() CPULimits {
	k.cpuMu.Lock()
	defer k.cpuMu.Unlock()
	return k.CPU
}
