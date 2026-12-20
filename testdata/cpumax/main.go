// Command cpumax spins for SPIN (a duration) and checks the share of one
// CPU that the cgroup's cpu.stat counted meanwhile against WANT_MIN and
// WANT_MAX, and whether it was throttled against WANT_THROTTLED (0 or 1).
// It prints "ok" or what went wrong.
//
// CPU time is wall time here: what the host takes away meanwhile for something
// else is included, so on a busy host (a CI runner) the share can stray. One
// of a few tries within the bounds will do; without the limit that is looked
// at, none is.
package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

func fail(format string, a ...any) {
	fmt.Printf(format+"\n", a...)
	os.Exit(1)
}

func stat() map[string]int64 {
	b, err := os.ReadFile("/sys/fs/cgroup/cpu.stat")
	if err != nil {
		fail("%v", err)
	}
	m := map[string]int64{}
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		k, v, _ := strings.Cut(l, " ")
		n, _ := strconv.ParseInt(v, 10, 64)
		m[k] = n
	}
	return m
}

func env(name string) float64 {
	f, err := strconv.ParseFloat(os.Getenv(name), 64)
	if err != nil {
		fail("%s: %v", name, err)
	}
	return f
}

const tries = 5

var sink uint64

func main() {
	spin, err := time.ParseDuration(os.Getenv("SPIN"))
	if err != nil {
		fail("SPIN: %v", err)
	}
	lo, hi := env("WANT_MIN"), env("WANT_MAX")
	var before, after map[string]int64
	var got []string
	for {
		before = stat()
		start := time.Now()
		for time.Since(start) < spin {
			for i := 0; i < 100000; i++ {
				sink += uint64(i) * 7
			}
		}
		wall := time.Since(start)
		after = stat()
		share := float64(after["usage_usec"]-before["usage_usec"]) / float64(wall.Microseconds())
		got = append(got, fmt.Sprintf("%.2f", share))
		if share >= lo && share <= hi {
			break
		}
		if len(got) == tries {
			fail("used %v of a CPU, want %.2f to %.2f (%v)", got, lo, hi, after)
		}
	}
	want := env("WANT_THROTTLED") != 0
	throttled := after["nr_throttled"] > before["nr_throttled"] && after["throttled_usec"] > before["throttled_usec"]
	if throttled != want {
		fail("throttled %v, want %v (%v)", throttled, want, after)
	}
	if want && after["nr_periods"] < after["nr_throttled"] {
		fail("nr_periods < nr_throttled (%v)", after)
	}
	fmt.Println("ok")
}
