package api

import (
	"net/http"
	"sync"
)

// Busy reports whether a container runs or is on its way to or from running:
// a bacon serve that was started on demand ends only when none is.
func (d *Daemon) Busy() bool {
	for _, c := range d.list() {
		c.mu.Lock()
		st := c.state
		c.mu.Unlock()
		if st == "running" || st == "restarting" || st == "removing" {
			return true
		}
	}
	return false
}

// StopAll stops the running containers, all at once, each as docker stop
// would.
func (d *Daemon) StopAll() {
	d.closing.Store(true)
	var wg sync.WaitGroup
	for _, c := range d.list() {
		wg.Go(func() { c.Stop(c.StopTimeout(), 0) })
	}
	wg.Wait()
}

// shutdown stops the containers and then ends bacon serve (bacon extension:
// bacon serve stop, the tray app and installers use it).
func (s *Server) shutdown(w http.ResponseWriter, r *http.Request) {
	if caller(r) != nil {
		writeErr(w, errFromContainer)
		return
	}
	if s.Shutdown == nil {
		writeErr(w, notFound("this server cannot be shut down"))
		return
	}
	s.D.StopAll()
	w.WriteHeader(204)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	go s.Shutdown()
}
