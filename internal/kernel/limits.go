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
	if k.PidsLimit <= 0 {
		return true
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.threads) < k.PidsLimit
}
