package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/shibukawa/bacon/internal/hostos"
)

// On Linux and macOS the system starts the service again when it crashed.
// The Run key of Windows does not, so there "bacon service start" starts
// "bacon service keep", which runs bacon serve and starts it again until it
// ends by itself, as after bacon serve stop.

const (
	keepFirst  = time.Second // the pause before the first restart
	keepMax    = time.Minute // it doubles up to this
	keepStable = 10 * time.Second
)

// serveArgs is what launchEngine runs.
func serveArgs(idle time.Duration) []string {
	switch {
	case idle > 0:
		return []string{"serve", "--idle", idle.String()}
	case runtime.GOOS == "windows":
		return []string{"service", "keep"}
	}
	return []string{"serve"}
}

// keeper runs bacon serve until it ends as wanted.
type keeper struct {
	// run also says whether bacon serve took requests before it ended.
	run   func() (code int, ran time.Duration, served bool)
	other func() bool // whether another bacon serve answers
	pause func(time.Duration)
	log   func(string)
}

func (k keeper) keep() int {
	wait := keepFirst
	for first := true; ; first = false {
		code, ran, served := k.run()
		if code == 0 {
			return 0
		}
		// One that cannot start would fail again: the port is taken, the
		// settings are wrong. Whoever started this waits for the answer.
		if first && !served {
			return code
		}
		if ran >= keepStable {
			wait = keepFirst
		}
		k.log(fmt.Sprintf("bacon serve ended with exit code %d after %v; starting it again in %v", code, ran.Round(time.Second), wait))
		k.pause(wait)
		wait = min(wait*2, keepMax)
		if k.other() {
			return 0
		}
	}
}

// keepServing is bacon service keep.
func keepServing(root, bacon string) int {
	return keeper{
		run: func() (int, time.Duration, bool) {
			cmd := exec.Command(bacon, "serve")
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			hostos.Background(cmd)
			start := time.Now()
			err := cmd.Run()
			if ee := (*exec.ExitError)(nil); err != nil && !errors.As(err, &ee) {
				fmt.Fprintln(os.Stderr, "bacon:", err)
				return 1, time.Since(start), false
			}
			i, err := readEngine(root) // left behind by one that crashed
			return cmd.ProcessState.ExitCode(), time.Since(start), err == nil && i.PID == cmd.Process.Pid
		},
		other: func() bool { return runningEngine(root) != nil },
		pause: time.Sleep,
		log:   func(s string) { fmt.Fprintf(os.Stderr, "%s: %s\n", time.Now().Format(time.DateTime), s) },
	}.keep()
}
