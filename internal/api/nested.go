package api

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/shibukawa/bacon/internal/duplex"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/nest"
	"github.com/shibukawa/bacon/internal/shim"
)

// Docker-in-docker: when a privileged container starts dockerd, a Daemon of
// its own answers (see package nest). It has its own images, containers,
// volumes and networks, in nested/ID of the store of the daemon above, so that
// they survive a restart of the container and go with it. The containers run
// beside their parent, not in it, but for programs in the parent it looks as
// with Docker: ports are published at addresses of the parent, and the sources
// of bind mounts are paths there.
//
// Unlike a container that mounts the Docker socket, one with its own daemon
// gets no access to the host that way: only what it has itself can be passed
// on to its containers.

// nested is the running daemon of a container.
type nested struct {
	d   *Daemon
	ctl *nest.Conn

	mu      sync.Mutex
	last    int
	answers map[int]chan error
	over    bool
}

// nestedDir is where the daemon of container id keeps its data. Paths on
// Windows are limited, so it has the short ID.
func (d *Daemon) nestedDir(id string) string {
	return filepath.Join(d.Store.Root, "nested", id[:min(12, len(id))])
}

// sweepNested deletes the data of daemons whose container is gone.
func (d *Daemon) sweepNested() {
	ents, _ := os.ReadDir(filepath.Join(d.Store.Root, "nested"))
	known := map[string]bool{}
	for id := range d.containers {
		known[filepath.Base(d.nestedDir(id))] = true
	}
	for _, e := range ents {
		if known[e.Name()] {
			continue
		}
		// A container that could not be loaded may still be there.
		if m, _ := filepath.Glob(filepath.Join(d.Store.Root, "containers", e.Name()+"*")); len(m) > 0 {
			continue
		}
		if err := os.RemoveAll(filepath.Join(d.Store.Root, "nested", e.Name())); err != nil {
			fmt.Fprintf(os.Stderr, "bacon: files of the Docker daemon of a removed container are left: %v\n", err)
		}
	}
}

// serveNested is the daemon of c while conn, the control connection of its
// dockerd, is open.
func (c *Ctr) serveNested(conn *duplex.Conn) {
	defer conn.Close()
	// One that was killed may still be stopping its containers.
	c.nestRun.Lock()
	defer c.nestRun.Unlock()
	n := &nested{ctl: nest.NewConn(conn), answers: map[int]chan error{}}
	var err error
	if n.d, err = c.openNested(n); err != nil {
		n.ctl.Send(nest.Message{Error: err.Error()})
		return
	}
	c.nestMu.Lock()
	c.nest = n
	c.nestMu.Unlock()
	if n.ctl.Send(nest.Message{Ready: true}) == nil {
		go n.d.StartByPolicy()
	}
	graceful := n.receive()
	n.end()
	if graceful {
		n.d.StopAll()
	} else {
		n.d.killAll()
	}
	n.d.leaveAll()
	c.nestMu.Lock()
	c.nest = nil
	c.nestMu.Unlock()
	if err := n.d.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "bacon: container %.12s: its Docker daemon: %v\n", c.ID, err)
	}
}

func (c *Ctr) openNested(n *nested) (*Daemon, error) {
	if !c.Host.Privileged {
		return nil, errors.New("the container is not privileged")
	}
	store, err := image.Open(c.d.nestedDir(c.ID))
	if err != nil {
		return nil, err
	}
	d, err := newDaemon(store, c, n)
	if err != nil {
		return nil, err
	}
	if d.lock == nil {
		d.Close()
		return nil, errors.New("its data is in use by another bacon serve")
	}
	d.Trace = c.d.Trace
	NewServer(d)
	return d, nil
}

// removeNested deletes the data of the daemon of c, which has ended.
func (c *Ctr) removeNested() {
	if !c.Host.Privileged {
		return
	}
	c.nestRun.Lock() // it may be stopping its containers
	defer c.nestRun.Unlock()
	if err := os.RemoveAll(c.d.nestedDir(c.ID)); err != nil {
		fmt.Fprintf(os.Stderr, "bacon: files of the Docker daemon of a removed container are left: %v\n", err)
	}
}

// killAll ends all containers at once, for a daemon that was killed itself.
func (d *Daemon) killAll() {
	d.closing.Store(true)
	var wg sync.WaitGroup
	for _, c := range d.list() {
		wg.Go(func() { c.Stop(0, 9) })
	}
	wg.Wait()
}

// leaveAll ends the processes of the stopped containers. They would keep the
// files in use, for a later dockerd as well as for removing them.
func (d *Daemon) leaveAll() {
	var wg sync.WaitGroup
	for _, c := range d.list() {
		c.mu.Lock() // also waits for a start, after which none can come
		sh := c.shim
		c.shim = nil
		c.mu.Unlock()
		if sh != nil {
			wg.Go(sh.Leave)
		}
	}
	wg.Wait()
}

// dialedNested takes connections of c to its own daemon. It reports whether
// what is one of their kinds.
func (c *Ctr) dialedNested(what string, conn *duplex.Conn) bool {
	if what == nest.Control {
		c.serveNested(conn)
		return true
	}
	addr, isPort := nest.ParsePort(what)
	if !isPort && what != nest.API {
		return false
	}
	c.nestMu.Lock()
	n := c.nest
	c.nestMu.Unlock()
	switch {
	case n == nil:
		conn.Close()
	case isPort:
		n.d.forward(addr, conn)
	default:
		n.d.guests.pass(guestConn{Conn: conn})
	}
	return true
}

// receive handles the messages of the container until its dockerd ends, and
// reports whether it ended in an orderly way.
func (n *nested) receive() (graceful bool) {
	for {
		m, err := n.ctl.Receive()
		if err != nil {
			return false
		}
		if m.Stop {
			return true
		}
		n.mu.Lock()
		ch := n.answers[m.ID]
		delete(n.answers, m.ID)
		n.mu.Unlock()
		if ch == nil {
			continue
		}
		if m.Error != "" {
			ch <- errors.New(m.Error)
		} else {
			ch <- nil
		}
	}
}

// end makes listen fail from now on.
func (n *nested) end() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.over = true
	for _, ch := range n.answers {
		ch <- errNestedEnds
	}
	n.answers = nil
}

var errNestedEnds = errors.New("the daemon is ending")

// listen makes the container above listen at addr.
func (n *nested) listen(addr string) error {
	ch := make(chan error, 1)
	n.mu.Lock()
	if n.over {
		n.mu.Unlock()
		return errNestedEnds
	}
	n.last++
	id := n.last
	n.answers[id] = ch
	n.mu.Unlock()
	if err := n.ctl.Send(nest.Message{ID: id, Listen: addr}); err != nil {
		return err
	}
	select {
	case err := <-ch:
		return err
	case <-time.After(10 * time.Second):
		return errors.New("the container does not answer")
	}
}

// hidePorts replaces the host addresses of published ports, which are in the
// container above, by some of the host that only bacon knows. The caller has
// claimed the ports.
func (d *Daemon) hidePorts(tcp, udp map[uint16]string) {
	for p := range tcp {
		tcp[p] = "127.0.0.1:0"
	}
	clear(udp) // not passed on
}

// listenNestedLocked publishes the claimed ports of c, if its daemon is that of a
// container. The caller holds c.mu.
func (c *Ctr) listenNestedLocked() error {
	if c.d.nest == nil {
		return nil
	}
	var done []string
	for key, addr := range c.publish {
		if !strings.HasSuffix(key, "/tcp") {
			continue
		}
		if err := c.d.nest.listen(addr); err != nil {
			for _, a := range done {
				c.d.nest.ctl.Send(nest.Message{Close: a})
			}
			return &apiError{500, fmt.Sprintf("driver failed programming external connectivity on endpoint %s: failed to bind host port for %s: %v", c.Name, addr, err)}
		}
		done = append(done, addr)
	}
	c.nestPorts = done
	return nil
}

func (c *Ctr) closeNestedLocked() {
	for _, a := range c.nestPorts {
		c.d.nest.ctl.Send(nest.Message{Close: a})
	}
	c.nestPorts = nil
}

// forward connects conn to the container that has published a port at addr.
func (d *Daemon) forward(addr string, conn *duplex.Conn) {
	defer conn.Close()
	d.mu.Lock()
	c := d.containers[d.ports[addr]]
	d.mu.Unlock()
	if c == nil {
		return
	}
	c.mu.Lock()
	sh, running, port := c.shim, c.state == "running", -1
	for key, a := range c.publish {
		if p, ok := strings.CutSuffix(key, "/tcp"); ok && a == addr {
			fmt.Sscan(p, &port)
		}
	}
	c.mu.Unlock()
	if !running || port < 0 {
		return
	}
	shims := []*shim.Shim{sh}
	for _, o := range d.list() { // those that share its network may listen there too
		if _, ok := o.Host.sharesNetwork(); !ok {
			continue
		}
		if own, err := d.netOwner(o); err != nil || own != c {
			continue
		}
		o.mu.Lock()
		if o.state == "running" {
			shims = append(shims, o.shim)
		}
		o.mu.Unlock()
	}
	at := ""
	for _, sh := range shims {
		if tcp, _, err := sh.Ports(); err == nil && tcp[uint16(port)] != "" {
			at = tcp[uint16(port)]
			break
		}
	}
	if at == "" {
		return // it does not listen yet
	}
	to, err := net.DialTimeout("tcp", at, 5*time.Second)
	if err != nil {
		return
	}
	defer to.Close()
	join(conn, to.(*net.TCPConn))
}

type halfCloser interface {
	net.Conn
	CloseWrite() error
}

// join copies between two connections until both directions have ended.
func join(a, b halfCloser) {
	var wg sync.WaitGroup
	for _, x := range [][2]halfCloser{{a, b}, {b, a}} {
		wg.Go(func() {
			buf := make([]byte, 32<<10)
			for {
				n, err := x[0].Read(buf)
				if n > 0 {
					if _, werr := x[1].Write(buf[:n]); werr != nil {
						// Nobody reads any more: the sender shall notice.
						x[0].Close()
						return
					}
				}
				if err != nil {
					x[1].CloseWrite()
					return
				}
			}
		})
	}
	wg.Wait()
}

// translateNested returns the host path of src, the source of a bind mount
// that a program in c asked its own daemon for, and whether c may only read it.
func (c *Ctr) translateNested(src string) (p string, readOnly bool, err error) {
	if c.d.isDockerSocket(src) { // of its daemon
		return src, false, nil
	}
	m, rest, ok := c.mountOf(src)
	if !ok {
		return "", false, badRequest(fmt.Sprintf("invalid mount source %s: in a container with its own Docker daemon it has to be in a bind mount or volume of that container (%s). bacon cannot mount files that only the container itself has", src, c.Name))
	}
	p = filepath.Join(m.Host, filepath.FromSlash(rest))
	if err := within(m.Host, p); err != nil {
		return "", false, badRequest(fmt.Sprintf("invalid mount source %s: %v", src, err))
	}
	return p, m.ReadOnly, nil
}

// checkNestedMounts checks again, at the start of c, that its bind mounts are
// in those of the container above: programs there may have replaced
// directories by links since.
func (c *Ctr) checkNestedMounts() error {
	if c.d.parent == nil {
		return nil
	}
next:
	for _, m := range c.mounts {
		if m.Volume != "" || m.Socket {
			continue
		}
		if within(filepath.Join(c.d.Store.Root, "volumes"), m.Host) == nil {
			continue // asked for by a container of that daemon
		}
		for _, o := range c.d.parent.mounts {
			if !o.Socket && within(o.Host, m.Host) == nil && (m.ReadOnly || !o.ReadOnly) {
				continue next
			}
		}
		return badRequest(fmt.Sprintf("the source of the mount at %s is not in a mount of container %s any more", m.Guest, c.d.parent.Name))
	}
	return nil
}

// within returns an error if p, which may not exist yet, leads out of root
// through links.
func within(root, p string) error {
	r, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	missing := ""
	for {
		q, err := filepath.EvalSymlinks(p)
		if err == nil {
			p = filepath.Join(q, missing)
			break
		}
		// A link to nowhere exists itself.
		if _, lerr := os.Lstat(p); lerr == nil || filepath.Dir(p) == p {
			return err
		}
		missing = filepath.Join(filepath.Base(p), missing)
		p = filepath.Dir(p)
	}
	if rel, err := filepath.Rel(r, p); err != nil || !filepath.IsLocal(rel) {
		return errors.New("it leads out of the mount")
	}
	return nil
}

// checkNestedDevices refuses devices of the host that the container above does
// not have itself.
func (d *Daemon) checkNestedDevices(host HostConfig) error {
	if d.parent == nil {
		return nil
	}
	up := d.parent.Host
	gpu := func(h HostConfig) bool {
		for _, r := range h.DeviceRequests {
			if r.wantsGPU() {
				return true
			}
		}
		return false
	}
	if gpu(host) && !gpu(up) {
		return badRequest(fmt.Sprintf("container %s, whose Docker daemon this is, has no GPU itself (docker run --gpus)", d.parent.Name))
	}
next:
	for _, dev := range host.Devices {
		for _, u := range up.Devices {
			if u.PathOnHost == dev.PathOnHost {
				continue next
			}
		}
		return badRequest(fmt.Sprintf("device %s: container %s, whose Docker daemon this is, does not have it itself", dev.PathOnHost, d.parent.Name))
	}
	return nil
}

// nestedWarnings says what a container does not get from the daemon of another.
func (d *Daemon) nestedWarnings(host HostConfig) []string {
	out := []string{}
	if d.parent != nil {
		for port := range host.PortBindings {
			if strings.HasSuffix(port, "/udp") {
				out = append(out, "bacon does not publish UDP ports of containers in containers ("+port+")")
			}
		}
	}
	return out
}

// nestedAddr is the address of the container above that publishes to ip.
func nestedAddr(ip string) string {
	if a, err := netip.ParseAddr(ip); err != nil || a.IsUnspecified() {
		return "0.0.0.0"
	}
	return ip
}
