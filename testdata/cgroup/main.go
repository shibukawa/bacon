// Command cgroup prints what Go's runtime and a reader of the cgroup see of
// the container's limits: GOMAXPROCS (which Go takes from cpu.max), and
// memory.max and pids.max.
package main

import (
	"fmt"
	"os"
	"runtime"
	"strings"
)

func main() {
	read := func(name string) string {
		b, err := os.ReadFile("/sys/fs/cgroup/" + name)
		if err != nil {
			return "error: " + err.Error()
		}
		return strings.TrimSpace(string(b))
	}
	fmt.Printf("GOMAXPROCS=%d cpu.max=%q memory.max=%q pids.max=%q\n",
		runtime.GOMAXPROCS(0), read("cpu.max"), read("memory.max"), read("pids.max"))
}
