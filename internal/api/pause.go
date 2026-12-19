package api

import (
	"fmt"
	"net/http"
)

// docker pause and unpause. The kernel of the container stops all its threads
// where a checkpoint would (kernel.Kernel.Pause), which is what the cgroup
// freezer does in Docker: the container stays running, signals wait until it
// is unpaused, and docker stats and top keep working.

func (s *Server) containerPause(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	if err := c.Pause(); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(204)
}

func (s *Server) containerUnpause(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	if err := c.Unpause(); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(204)
}

// Pause stops all processes of the running container.
func (c *Ctr) Pause() error {
	c.mu.Lock()
	if c.state != "running" {
		c.mu.Unlock()
		return conflict(fmt.Sprintf("Container %s is not running", c.ID))
	}
	if c.paused {
		c.mu.Unlock()
		return conflict(fmt.Sprintf("Container %s is already paused", c.ID))
	}
	sh, exitCh := c.shim, c.exitCh
	c.mu.Unlock()
	if err := sh.Pause(); err != nil {
		return fmt.Errorf("cannot pause container %s: %w", c.ID, err)
	}
	c.mu.Lock()
	if c.state != "running" || c.exitCh != exitCh { // it ended meanwhile
		c.mu.Unlock()
		return conflict(fmt.Sprintf("Container %s is not running", c.ID))
	}
	c.paused = true
	c.mu.Unlock()
	c.event("pause", nil)
	return nil
}

// Unpause lets the processes of a paused container go on.
func (c *Ctr) Unpause() error {
	c.mu.Lock()
	if c.state != "running" || !c.paused {
		c.mu.Unlock()
		return conflict(fmt.Sprintf("Container %s is not paused", c.ID))
	}
	sh := c.shim
	c.mu.Unlock()
	if err := sh.Resume(); err != nil {
		return fmt.Errorf("cannot unpause container %s: %w", c.ID, err)
	}
	c.mu.Lock()
	c.paused = false
	c.mu.Unlock()
	c.event("unpause", nil)
	return nil
}

// unpauseToEnd resumes a paused container after a signal that ends it was
// sent, as Docker does, so that it can end.
func (c *Ctr) unpauseToEnd() {
	c.mu.Lock()
	sh, paused := c.shim, c.paused && c.state == "running"
	c.paused = false
	c.mu.Unlock()
	if paused {
		sh.Resume()
	}
}

func (c *Ctr) isPaused() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paused
}

// dockerStateLocked is the state as Docker reports it: a paused container is
// "paused" rather than "running". The caller holds c.mu.
func (c *Ctr) dockerStateLocked() string {
	if c.state == "running" && c.paused {
		return "paused"
	}
	return c.state
}
