package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/shim"
)

// Containers outlive the daemon, except with AutoRemove. What the daemon knows
// about one is in containers/<id>/container.json, next to its files (see
// package shim). Output (docker logs) is not kept. User-defined networks are
// in networks.json, because a container does not start without its networks.

// lostCode is the exit code of containers that ran when the daemon ended.
const lostCode = 255

// savedCtr is container.json.
type savedCtr struct {
	ID, Name   string
	Created    time.Time
	Config     ContainerConfig
	Host       HostConfig
	Image      *image.Image // its record in the store may be gone (rmi -f)
	Mounts     []mount
	Networks   []savedEndpoint
	State      string
	ExitCode   int
	OOMKilled  bool   `json:",omitempty"`
	Error      string `json:",omitempty"`
	StartedAt  time.Time
	FinishedAt time.Time
	Health     *Health `json:",omitempty"`
	// Stopped and RestartCount are for the restart policy.
	Stopped      bool `json:",omitempty"`
	RestartCount int  `json:",omitempty"`
}

type savedEndpoint struct {
	Ref, NetworkID string
	EndpointConfig
}

type savedNetwork struct {
	ID      string
	Created time.Time
	Builtin bool `json:",omitempty"`
	NetworkCreateRequest
}

func (d *Daemon) ctrFile(id string) string {
	return filepath.Join(d.Store.Root, "containers", id, "container.json")
}

func (d *Daemon) networksFile() string { return filepath.Join(d.Store.Root, "networks.json") }

// openState takes over the containers of the last daemon. Only one daemon at a
// time can own them; the containers of others end with their daemon.
func (d *Daemon) openState() error {
	lock, err := shim.Lock(filepath.Join(d.Store.Root, "serve.lock"), 2*time.Second)
	if errors.Is(err, shim.ErrLocked) {
		fmt.Fprintf(os.Stderr, "bacon: another bacon serve uses %s: its containers are not shown here, and containers of this one will not be kept when it ends\n", d.Store.Root)
		return nil
	}
	if err != nil {
		return err
	}
	d.lock = lock
	if err := d.loadNetworks(); err != nil {
		return err
	}
	ents, err := os.ReadDir(filepath.Join(d.Store.Root, "containers"))
	if err != nil {
		return err
	}
	for _, e := range ents {
		c, err := d.loadCtr(e.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue // not of a daemon
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "bacon: container %.12s: %v\n", e.Name(), err)
			continue
		}
		d.containers[c.ID] = c
	}
	d.sweepNested()
	return nil
}

func (d *Daemon) loadCtr(id string) (*Ctr, error) {
	b, err := os.ReadFile(d.ctrFile(id))
	if err != nil {
		return nil, err
	}
	var s savedCtr
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	if s.ID != id || s.Image == nil {
		return nil, errors.New("container.json is damaged")
	}
	c := d.newCtr(s.Name, s.Config, s.Host, s.Image)
	c.ID, c.Created, c.mounts = s.ID, s.Created, s.Mounts
	for _, ep := range s.Networks {
		c.nets = append(c.nets, endpoint{ref: ep.Ref, networkID: ep.NetworkID, EndpointConfig: ep.EndpointConfig})
	}
	c.state, c.exitCode, c.errMsg, c.startedAt, c.finishedAt = s.State, s.ExitCode, s.Error, s.StartedAt, s.FinishedAt
	c.oomKilled = s.OOMKilled
	c.health = s.Health
	c.stopped, c.restarts = s.Stopped, s.RestartCount
	if c.state == "restarting" { // the restart is up to StartByPolicy
		c.state = "exited"
	}
	if c.state == "running" {
		c.state, c.exitCode, c.finishedAt = "exited", lostCode, time.Now()
		c.errMsg = "bacon serve ended while the container was running"
		if c.health != nil {
			c.health.Status = healthUnhealthy // as after any end
		}
		if err := c.saveLocked(); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// kept reports whether the container outlives the daemon.
func (c *Ctr) kept() bool { return c.d.lock != nil && !c.Host.AutoRemove }

// saveLocked writes container.json. The caller holds c.mu but not d.mu.
func (c *Ctr) saveLocked() error {
	if !c.kept() || c.state == "removing" {
		return nil
	}
	s := savedCtr{
		ID: c.ID, Created: c.Created, Config: c.Config, Host: c.Host, Image: c.Image, Mounts: c.mounts,
		State: c.state, ExitCode: c.exitCode, OOMKilled: c.oomKilled, Error: c.errMsg, StartedAt: c.startedAt, FinishedAt: c.finishedAt, Health: c.health,
		Stopped: c.stopped, RestartCount: c.restarts,
	}
	c.d.mu.Lock()
	s.Name = c.Name
	for _, ep := range c.nets {
		s.Networks = append(s.Networks, savedEndpoint{ep.ref, ep.networkID, ep.EndpointConfig})
	}
	c.d.mu.Unlock()
	b, err := json.Marshal(&s)
	if err != nil {
		return err
	}
	p := c.d.ctrFile(c.ID)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return image.WriteFile(p, b)
}

// updateLocked is saveLocked for changes that take place even if they cannot
// be saved.
func (c *Ctr) updateLocked() {
	if err := c.saveLocked(); err != nil {
		fmt.Fprintf(os.Stderr, "bacon: container %.12s: %v\n", c.ID, err)
	}
}

func (c *Ctr) update() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.updateLocked()
}

func (d *Daemon) loadNetworks() error {
	b, err := os.ReadFile(d.networksFile())
	if errors.Is(err, fs.ErrNotExist) {
		// Containers refer to the predefined ones by ID as well.
		return d.saveNetworksLocked()
	}
	if err != nil {
		return err
	}
	var saved []savedNetwork
	if err := json.Unmarshal(b, &saved); err != nil {
		return fmt.Errorf("%s: %w", d.networksFile(), err)
	}
	d.networks = map[string]*network{}
	for _, s := range saved {
		d.networks[s.ID] = &network{ID: s.ID, Created: s.Created, builtin: s.Builtin, NetworkCreateRequest: s.NetworkCreateRequest}
	}
	return nil
}

// saveNetworksLocked writes networks.json. The caller holds d.mu.
func (d *Daemon) saveNetworksLocked() error {
	if d.lock == nil {
		return nil
	}
	var saved []savedNetwork
	for _, n := range d.networks {
		saved = append(saved, savedNetwork{n.ID, n.Created, n.builtin, n.NetworkCreateRequest})
	}
	b, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	return image.WriteFile(d.networksFile(), b)
}
