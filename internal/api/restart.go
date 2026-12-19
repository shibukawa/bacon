package api

import (
	"fmt"
	"os"
	"sync"
	"time"
)

// RestartPolicy is HostConfig.RestartPolicy (docker run --restart).
type RestartPolicy struct {
	Name              string `json:"Name"`
	MaximumRetryCount int    `json:"MaximumRetryCount"`
}

// The delay before a restart starts at restartMinDelay and doubles with each
// restart up to restartMaxDelay, as in Docker. A run of restartResetAfter or
// more starts it over.
const (
	restartMinDelay   = 100 * time.Millisecond
	restartMaxDelay   = time.Minute
	restartResetAfter = 10 * time.Second
)

// validateRestartPolicy refuses the policies that Docker refuses.
func validateRestartPolicy(host HostConfig) error {
	p := host.RestartPolicy
	switch p.Name {
	case "", "no", "always", "unless-stopped", "on-failure":
	default:
		return badRequest(fmt.Sprintf("invalid restart policy: unknown policy '%s'; use one of 'no', 'always', 'on-failure', or 'unless-stopped'", p.Name))
	}
	if p.MaximumRetryCount < 0 {
		return badRequest("invalid restart policy: maximum retry count cannot be negative")
	}
	if p.MaximumRetryCount > 0 && p.Name != "on-failure" {
		return badRequest("invalid restart policy: maximum retry count can only be used with 'on-failure'")
	}
	if host.AutoRemove && p.restarts() {
		return badRequest("conflicting options: cannot specify both --restart and --rm")
	}
	return nil
}

// restarts reports whether the policy restarts the container at all.
func (p RestartPolicy) restarts() bool { return p.Name != "" && p.Name != "no" }

// wants reports whether the policy restarts a container that ended with code
// after count restarts. stopped is whether a user stopped it: then only
// "always" restarts it, and only when bacon serve starts; while the daemon
// runs, a stopped container is never restarted.
func (p RestartPolicy) wants(code int, stopped bool, count int) bool {
	switch p.Name {
	case "always":
		return true
	case "unless-stopped":
		return !stopped
	case "on-failure":
		return code != 0 && (p.MaximumRetryCount == 0 || count < p.MaximumRetryCount)
	}
	return false
}

// nextRestartDelayLocked returns how long to wait before the next restart.
// The caller holds c.mu.
func (c *Ctr) nextRestartDelayLocked() time.Duration {
	if c.restartDelay == 0 || c.finishedAt.Sub(c.startedAt) >= restartResetAfter {
		c.restartDelay = restartMinDelay
	} else {
		c.restartDelay = min(2*c.restartDelay, restartMaxDelay)
	}
	return c.restartDelay
}

// scheduleRestartLocked decides, when a run of the container has ended with
// code, whether its policy restarts it, and if so, has it restart after a
// while. The caller holds c.mu and has set the state of the ended run.
func (c *Ctr) scheduleRestartLocked(code int) bool {
	if c.state != "exited" || c.stopped || c.d.closing.Load() || !c.Host.RestartPolicy.wants(code, false, c.restarts) {
		return false
	}
	c.state = "restarting"
	var t *time.Timer
	t = time.AfterFunc(c.nextRestartDelayLocked(), func() {
		c.mu.Lock()
		if c.restartTimer != t || c.state != "restarting" { // stopped, started or removed meanwhile
			c.mu.Unlock()
			return
		}
		c.restartTimer = nil
		c.restarts++
		err := c.startLocked(false)
		if err == nil {
			c.mu.Unlock()
			c.event("start", nil)
			return
		}
		c.startFailedLocked(err)
		c.mu.Unlock()
		fmt.Fprintf(os.Stderr, "bacon: container %.12s could not be restarted: %v\n", c.ID, err)
	})
	c.restartTimer = t
	return true
}

// cancelRestartLocked stops a restart that is waiting. The caller holds c.mu.
func (c *Ctr) cancelRestartLocked() {
	if c.restartTimer != nil {
		c.restartTimer.Stop()
		c.restartTimer = nil
	}
}

// markStoppedLocked records that a user stopped the container, so that its
// policy does not restart it. Containers that bacon serve stops when it ends
// are not marked: they come back with the next one. The caller holds c.mu.
func (c *Ctr) markStoppedLocked() {
	if !c.d.closing.Load() {
		c.stopped = true
	}
}

// StartByPolicy starts the containers that their restart policy restarts when
// bacon serve starts, like the Docker daemon does: those with "always", those
// with "unless-stopped" that no user stopped, and those with "on-failure" that
// failed. Call it once the hooks of the daemon are set.
func (d *Daemon) StartByPolicy() {
	var owners sync.WaitGroup // those that use the network of another one start after them
	for _, c := range d.list() {
		c.mu.Lock()
		want := c.state == "exited" && c.Host.RestartPolicy.wants(c.exitCode, c.stopped, c.restarts)
		c.mu.Unlock()
		if want {
			_, shares := c.Host.sharesNetwork()
			if !shares {
				owners.Add(1)
			}
			go func() {
				if shares {
					owners.Wait()
				} else {
					defer owners.Done()
				}
				if err := c.Start(); err != nil {
					fmt.Fprintf(os.Stderr, "bacon: container %.12s could not be restarted: %v\n", c.ID, err)
				}
			}()
		}
	}
}
