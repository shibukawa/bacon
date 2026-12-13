package api

import (
	"cmp"
	"context"
	"sort"
	"strings"
	"time"

	"github.com/shibukawa/tct/internal/kernel"
	"github.com/shibukawa/tct/internal/otlp"
	"github.com/shibukawa/tct/internal/shim"
)

// What the built-in monitor (package monitor) reads from the daemon.

// Containers returns all containers, the newest first.
func (d *Daemon) Containers() []*Ctr { return d.list() }

// Info describes a container without asking its process.
type Info struct {
	ID, Name, Image  string
	Project, Service string // of docker compose
	State            string // created, running, exited, removing
	Status           string // State in words, like docker ps
	Health           string `json:",omitempty"`
	Failing          string `json:",omitempty"` // why the last health check failed
	Error            string `json:",omitempty"`
	ExitCode         int
	Created          time.Time
	Started          time.Time // of the last run; zero if there was none
}

func (c *Ctr) Info() Info {
	i := Info{
		ID: c.ID, Name: c.Name, Image: c.Config.Image, Created: c.Created, Status: c.statusString(),
		Project: c.Config.Labels["com.docker.compose.project"], Service: c.Config.Labels["com.docker.compose.service"],
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	i.State, i.ExitCode, i.Error, i.Started = c.state, c.exitCode, c.errMsg, c.startedAt
	if h := c.healthStatusLocked(); h != healthNone {
		i.Health = h
	}
	i.Failing = c.failingLocked()
	return i
}

// Service is the short name of the container: its service of docker compose, or
// its name. It takes no locks.
func (c *Ctr) Service() string {
	return cmp.Or(c.Config.Labels["com.docker.compose.service"], c.Name)
}

// Port is a published port.
type Port struct {
	Host      string // address
	HostPort  int
	Container int
	Proto     string
}

// Published lists the published ports. It asks the container's process.
func (c *Ctr) Published() []Port {
	out := []Port{}
	for _, p := range c.ports() {
		out = append(out, Port{p["IP"].(string), p["PublicPort"].(int), p["PrivatePort"].(int), p["Type"].(string)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Container < out[j].Container })
	return out
}

// running returns the process of a running container.
func (c *Ctr) running() (*shim.Shim, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != "running" {
		return nil, conflict("container is not running")
	}
	return c.shim, nil
}

// Stats returns the resource use of a running container.
func (c *Ctr) Stats() (shim.Stats, error) {
	sh, err := c.running()
	if err != nil {
		return shim.Stats{}, err
	}
	return sh.Stats()
}

// Watch makes the container report requests with the ID of a trace for some
// seconds.
func (c *Ctr) Watch() {
	if sh, err := c.running(); err == nil {
		sh.Watch()
	}
}

// KeepFiles makes the container keep files that go through its HTTP
// connections, see shim.Shim.KeepFiles.
func (c *Ctr) KeepFiles(dir string) {
	if sh, err := c.running(); err == nil {
		sh.KeepFiles(dir)
	}
}

// KeepTalks makes the container pass on the messages of JSON-RPC and streams,
// see shim.Shim.KeepTalks.
func (c *Ctr) KeepTalks() {
	if sh, err := c.running(); err == nil {
		sh.KeepTalks()
	}
}

// process returns the process of the container, which is there until the
// container is removed, or nil.
func (c *Ctr) process() *shim.Shim {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.shim
}

// ForgetFiles drops the files that the container keeps in memory.
func (c *Ctr) ForgetFiles() {
	if sh := c.process(); sh != nil {
		sh.ForgetFiles()
	}
}

// File returns a file that the container keeps in memory.
func (c *Ctr) File(id uint64) ([]byte, error) {
	if sh := c.process(); sh != nil {
		return sh.File(id)
	}
	return nil, conflict("the container has no process")
}

// UsedIn returns what the container used in some times, see shim.Shim.UsedIn.
func (c *Ctr) UsedIn(times [][2]int64) ([]*otlp.Used, error) {
	sh, err := c.running()
	if err != nil {
		return nil, err
	}
	return sh.UsedIn(times)
}

// Processes lists the processes of a running container.
func (c *Ctr) Processes() ([]kernel.ProcInfo, error) {
	sh, err := c.running()
	if err != nil {
		return nil, err
	}
	return sh.Processes()
}

// Details is the configuration of a container.
type Details struct {
	Command    []string
	User       string   `json:",omitempty"`
	WorkingDir string   `json:",omitempty"`
	Env        []string // only the names, as the values may be secret
	Labels     map[string]string
	Mounts     []MountInfo
	Networks   []string
	Memory     int64  // limit in bytes; 0: the default
	Restart    string `json:",omitempty"`
	AutoRemove bool
	Privileged bool
	Devices    []string
}

type MountInfo struct {
	Type, Source, Target string
	ReadOnly             bool
}

// env returns the environment as configured; later entries win.
func (c *Ctr) env() map[string]string {
	m := map[string]string{}
	for _, l := range [][]string{c.Image.Config.Config.Env, c.Config.Env} {
		for _, kv := range l {
			k, v, _ := strings.Cut(kv, "=")
			m[k] = v
		}
	}
	return m
}

// Env returns the value of one variable.
func (c *Ctr) Env(name string) (string, bool) {
	v, ok := c.env()[name]
	return v, ok
}

func (c *Ctr) Details() Details {
	cfg, h := c.Config, c.Host
	d := Details{
		Command: c.argv(), User: cfg.User, WorkingDir: cfg.WorkingDir, Env: []string{}, Labels: notNil(cfg.Labels),
		Mounts: []MountInfo{}, Networks: []string{}, Memory: h.Memory, Restart: h.RestartPolicy.Name,
		AutoRemove: h.AutoRemove, Privileged: h.Privileged, Devices: []string{},
	}
	for k := range c.env() {
		d.Env = append(d.Env, k)
	}
	sort.Strings(d.Env)
	for _, m := range c.mounts {
		i := MountInfo{Type: "bind", Source: m.Host, Target: m.Guest, ReadOnly: m.ReadOnly}
		if m.Volume != "" {
			i.Type, i.Source = "volume", m.Volume
		}
		d.Mounts = append(d.Mounts, i)
	}
	for n := range c.networksInfo() {
		d.Networks = append(d.Networks, n)
	}
	sort.Strings(d.Networks)
	for _, v := range h.Devices {
		d.Devices = append(d.Devices, v.PathOnHost)
	}
	return d
}

// LogEntry is a piece of output, not necessarily a line.
type LogEntry struct {
	At      time.Time
	Stream  int // 1 stdout, 2 stderr
	Data    []byte
	Skipped bool // output before this was lost because the reader was too slow
}

// WatchLogs passes the last lines of the output to emit (tail < 0: all that is
// kept) and, with follow, what comes until ctx is done or the container is
// removed, also over several runs. The container never waits for it. idle is
// called when there is nothing more for now.
func (c *Ctr) WatchLogs(ctx context.Context, tail int, follow bool, emit func(LogEntry) error, idle func() error) error {
	f := c.out.watch(tail)
	defer f.close()
	if !follow {
		f.finish()
	}
	for {
		e, ok, skipped, ended := f.read()
		if ok || skipped {
			if err := emit(LogEntry{e.at, e.stream, e.data, skipped}); err != nil {
				return err
			}
		}
		if ended {
			return idle()
		}
		if ok {
			continue
		}
		if err := idle(); err != nil {
			return err
		}
		select {
		case <-f.wake:
		case <-ctx.Done():
			return ctx.Err()
		case <-c.removed:
			return nil
		}
		// Waking up and sending for every line would take CPU time from the
		// container.
		time.Sleep(watchPause)
	}
}

const watchPause = 20 * time.Millisecond

// LogStart returns from when on the log of the container is complete: the zero
// time if nothing was dropped yet.
func (c *Ctr) LogStart() time.Time {
	l := c.out
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.first == 0 || len(l.entries) == 0 {
		return time.Time{}
	}
	return l.entries[0].at
}
