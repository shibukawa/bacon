package main

import (
	"os"
	"runtime"
	"runtime/pprof"
	"time"
)

// cpuProfile writes a CPU profile of this process to BACON_CPUPROFILE, of a
// minute after BACON_CPUPROFILE_DELAY (a duration, 0 by default): for
// looking at where a container's time goes (bacon run --in-process). The
// profiles of blocking and of contended mutexes of the same minute go to
// BACON_CPUPROFILE.block and .mutex.
func cpuProfile() {
	path := os.Getenv("BACON_CPUPROFILE")
	if path == "" {
		return
	}
	delay, _ := time.ParseDuration(os.Getenv("BACON_CPUPROFILE_DELAY"))
	go func() {
		time.Sleep(delay)
		f, err := os.Create(path)
		if err != nil {
			return
		}
		if pprof.StartCPUProfile(f) != nil {
			f.Close()
			return
		}
		runtime.SetBlockProfileRate(10000) // one in 10 µs blocked
		runtime.SetMutexProfileFraction(10)
		time.Sleep(time.Minute)
		pprof.StopCPUProfile()
		f.Close()
		for _, name := range []string{"block", "mutex"} {
			if w, err := os.Create(path + "." + name); err == nil {
				pprof.Lookup(name).WriteTo(w, 0)
				w.Close()
			}
		}
	}()
}
