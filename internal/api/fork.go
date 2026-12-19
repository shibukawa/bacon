package api

import (
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/shibukawa/bacon/internal/container"
)

// ForkRequest is the body of POST /containers/{id}/fork.
type ForkRequest struct {
	Labels     map[string]string `json:"Labels"`
	HostConfig struct {
		PortBindings map[string][]PortBinding `json:"PortBindings"`
		AutoRemove   bool                     `json:"AutoRemove"`
	} `json:"HostConfig"`
}

// Fork copies the running container src into a new running container (a bacon
// extension: POST /containers/{id}/fork). The copy continues from src's
// current state (processes, memory, open files, writable layer) and gets its
// own port bindings; everything else is taken over from src. src's shim
// writes a checkpoint, and a new shim runs the copy from it: WHP maps guest
// memory for only one partition per process.
func (d *Daemon) Fork(src *Ctr, name string, req ForkRequest) (*Ctr, error) {
	cfg := src.Config
	cfg.Labels = map[string]string{}
	maps.Copy(cfg.Labels, src.Config.Labels)
	maps.Copy(cfg.Labels, req.Labels)
	host := src.Host
	host.PortBindings = req.HostConfig.PortBindings
	host.AutoRemove = req.HostConfig.AutoRemove
	taken := func() error {
		return conflict(fmt.Sprintf("Conflict. The container name \"/%s\" is already in use.", strings.TrimPrefix(name, "/")))
	}
	d.mu.Lock()
	if name == "" {
		name = d.uniqueName()
	} else if d.byNameLocked(name) != nil {
		d.mu.Unlock()
		return nil, taken()
	}
	// The names and addresses of src go on to mean only src; the copy is found
	// by its own.
	nets := slices.Clone(src.nets)
	for i := range nets {
		nets[i].Aliases, nets[i].IPAMConfig, nets[i].ip = nil, nil, netip.Addr{}
	}
	d.mu.Unlock()
	c := d.newCtr(name, cfg, host, src.Image)
	c.mounts, c.nets = src.mounts, nets
	src.mu.Lock()
	sh, running, paused := src.shim, src.state == "running", src.paused
	c.rows, c.cols = src.rows, src.cols
	src.mu.Unlock()
	if !running {
		return nil, conflict(fmt.Sprintf("Container %s is not running", src.ID[:12]))
	}
	if paused {
		return nil, src.errPaused("fork")
	}
	ck, err := sh.Checkpoint(c.ID)
	if err == nil {
		err = container.TakeFork(d.Store, src.ID, c.ID)
	}
	if err != nil {
		ck.Close()
		container.ForgetFork(d.Store, src.ID, c.ID) // if the shim ended halfway
		return nil, &apiError{500, "fork: " + err.Error()}
	}
	// Locked until the copy is known, so that its end is handled after that.
	c.mu.Lock()
	c.ck = ck
	err = c.startLocked(true)
	c.ck = nil
	ck.Close()
	if err == nil {
		d.mu.Lock()
		if d.byNameLocked(name) != nil { // taken meanwhile
			err = taken()
		} else {
			d.containers[c.ID] = c
			d.updatePeersLocked()
		}
		d.mu.Unlock()
	} else {
		d.releasePorts(c)
		err, _ = startError(err)
	}
	started := c.state == "running"
	c.mu.Unlock()
	if err != nil {
		if started {
			d.Remove(c, true)
		} else {
			d.mu.Lock()
			d.releaseIPsLocked(c)
			d.mu.Unlock()
			container.ForgetFork(d.Store, src.ID, c.ID) // not restored
		}
		return nil, err
	}
	c.event("create", map[string]string{"forkedFrom": src.ID})
	c.event("start", nil)
	return c, nil
}

// publishedAddrs returns the host addresses a running container listens on
// for its published ports, by container port.
func (c *Ctr) publishedAddrs() map[string]string {
	c.mu.Lock()
	sh, running, out := c.shim, c.state == "running", map[string]string{}
	maps.Copy(out, c.publish)
	c.mu.Unlock()
	if !running || len(c.portBindings()) == 0 {
		return nil
	}
	if c.d.parent != nil {
		return out // only bacon uses the others
	}
	tcp, udp, _ := sh.Ports()
	for p, a := range tcp {
		out[portKey(int(p), "tcp")] = a
	}
	for p, a := range udp {
		out[portKey(int(p), "udp")] = a
	}
	return out
}

// portKey is a key of PortBindings: 80/tcp.
func portKey(port int, proto string) string { return strconv.Itoa(port) + "/" + proto }

// hostPort resolves a port binding to the host address in use: the one
// listened on if the container listens on the port, else the one claimed when
// it started (a binding to port 0 or none gets one then), else the configured one. A
// port on all addresses is 0.0.0.0, as Docker shows it.
func (c *Ctr) hostPort(addrs map[string]string, port int, proto string, b PortBinding) (string, int) {
	ip, hp := b.HostIP, b.HostPort
	if ip == "" || ip == "0.0.0.0" || ip == "::" { // as spec makes it
		ip = "127.0.0.1"
		if c.allAddrs.Load() {
			ip = "0.0.0.0"
		}
	}
	if c.d.parent != nil {
		ip = nestedAddr(b.HostIP)
	}
	if a, ok := addrs[portKey(port, proto)]; ok {
		if h, p, err := net.SplitHostPort(a); err == nil {
			ip, hp = h, p
		}
	}
	if ip == "::" {
		ip = "0.0.0.0"
	}
	n, _ := strconv.Atoi(hp)
	return ip, n
}
