package api

import (
	"path"
	"slices"
	"strings"

	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/shim"
)

// The processes of containers connect directly to each other (see
// kernel.JoinNetwork). The daemon tells each one which others share a network
// with it, at its start and whenever that changes.

// netRun is how others reach a running container.
type netRun struct {
	addr, token string
	// peers has the latest table that its process does not know yet. Sending
	// may take long, so a goroutine does it. Closed at the end of the run.
	peers chan []kernel.Peer
}

// ipLocked is the address as the API shows it. The caller holds d.mu.
func (c *Ctr) ipLocked() string {
	if !c.up.Load() || !c.ip.IsValid() {
		return ""
	}
	return c.ip.String()
}

func (c *Ctr) ipAddress() string {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()
	return c.ipLocked()
}

// networkSpec is nil for a container that has no network with others.
func (c *Ctr) networkSpec(token string) *kernel.NetworkSpec {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()
	for _, ep := range c.nets {
		if n := c.d.networks[ep.networkID]; n != nil && n.connects() {
			return &kernel.NetworkSpec{IP: c.ip, Token: token, Peers: c.d.peersLocked(c)}
		}
	}
	return nil
}

// dnsDirect reports whether /etc/resolv.conf has the --dns servers
// themselves, as on Docker's default network, which has no DNS server: the
// container is only on built-in networks and has no links, which bacon
// resolves by the DNS server of the network.
func (c *Ctr) dnsDirect() bool {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()
	for _, ep := range c.nets {
		if n := c.d.networks[ep.networkID]; n == nil || !n.builtin || len(ep.Links) > 0 {
			return false
		}
	}
	return true
}

// connects reports whether containers on the network reach each other.
func (n *network) connects() bool { return n.Driver != "host" && n.Driver != "null" }

// hasNames reports whether they know each other's names. As in Docker, those
// on the default network only have links.
func (n *network) hasNames() bool { return n.connects() && !n.builtin }

// peersLocked returns the running containers that c reaches, and c itself.
// The caller holds d.mu.
func (d *Daemon) peersLocked(c *Ctr) []kernel.Peer {
	// The main address comes first, also after leaving its network.
	peers := []kernel.Peer{{IP: c.ip, Bits: 32}}
	// add returns the entry for the IP of p, which is p itself if it is new.
	add := func(p kernel.Peer) *kernel.Peer {
		i := slices.IndexFunc(peers, func(o kernel.Peer) bool { return o.IP == p.IP })
		if i < 0 {
			i, peers = len(peers), append(peers, p)
		}
		return &peers[i]
	}
	for _, ep := range c.nets {
		n := d.networks[ep.networkID]
		if n == nil || !n.connects() {
			continue
		}
		self := add(kernel.Peer{IP: ep.ip})
		self.Bits, self.Gateway = n.subnet().Bits(), n.gateway()
		if n.hasNames() {
			self.Names = append(self.Names, c.namesIn(ep)...)
		}
	}
	for _, o := range d.containers {
		if o == c || o.run == nil {
			continue
		}
		for _, ep := range c.nets {
			n := d.networks[ep.networkID]
			if n == nil || !n.connects() {
				continue
			}
			for _, oep := range o.nets {
				if oep.networkID != ep.networkID {
					continue
				}
				p := add(kernel.Peer{IP: oep.ip, Addr: o.run.addr, Token: o.run.token})
				if n.hasNames() {
					p.Names = append(p.Names, o.namesIn(oep)...)
				}
				for _, l := range ep.Links {
					if target, alias := parseLink(l); o.is(target) {
						p.Names = append(p.Names, strings.ToLower(alias))
					}
				}
			}
		}
	}
	return peers
}

// namesIn returns the names of the container on a network.
func (c *Ctr) namesIn(ep endpoint) []string {
	names := append([]string{c.Name, c.ID[:12]}, ep.Aliases...)
	for i, n := range names {
		names[i] = strings.ToLower(n)
	}
	return names
}

// is reports whether ref names the container.
func (c *Ctr) is(ref string) bool {
	return ref != "" && (c.Name == ref || len(ref) >= 12 && strings.HasPrefix(c.ID, ref))
}

// parseLink splits CONTAINER[:ALIAS].
func parseLink(l string) (target, alias string) {
	target, alias, _ = strings.Cut(l, ":")
	target = strings.TrimPrefix(target, "/")
	if alias == "" {
		alias = target
	}
	return target, path.Base(alias)
}

// checkLinksLocked reports links to unknown containers, like Docker only
// those on the default network. The caller holds d.mu.
func (d *Daemon) checkLinksLocked(host HostConfig) error {
	if m := host.NetworkMode; m != "" && m != "default" && m != "bridge" {
		return nil
	}
links:
	for _, l := range host.Links {
		target, _ := parseLink(l)
		for _, c := range d.containers {
			if c.is(target) {
				continue links
			}
		}
		return badRequest("could not get container for " + target)
	}
	return nil
}

// joinPeers makes the container, whose process just started, known to others.
func (c *Ctr) joinPeers(addr, token string) {
	if addr == "" {
		return
	}
	r := &netRun{addr: addr, token: token, peers: make(chan []kernel.Peer, 1)}
	c.d.mu.Lock()
	c.run = r
	c.d.updatePeersLocked()
	c.d.mu.Unlock()
	go r.send(c.shim)
}

func (r *netRun) send(sh *shim.Shim) {
	for peers := range r.peers {
		sh.SetPeers(peers)
	}
}

func (c *Ctr) leavePeers() {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()
	if c.run == nil {
		return
	}
	close(c.run.peers)
	c.run = nil
	c.d.updatePeersLocked()
}

// updatePeersLocked tells all running containers whom they reach now. The
// caller holds d.mu.
func (d *Daemon) updatePeersLocked() {
	for _, c := range d.containers {
		if c.run == nil {
			continue
		}
		select {
		case <-c.run.peers: // outdated
		default:
		}
		c.run.peers <- d.peersLocked(c)
	}
}
