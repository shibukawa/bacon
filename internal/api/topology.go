package api

import (
	"cmp"
	"net/netip"
	"slices"
	"strings"
)

// Place is where a container stands among the others: what the map of the
// monitor is drawn from.
type Place struct {
	ID, Name, Service, Project, Image string
	Shape                             string // label bacon.ui.shape
	State, Hostname                   string
	IP                                netip.Addr // the main one, see Has
	Networks                          []Presence
	Needs                             []string // services of the project: depends_on of docker compose
	Links                             []Link   // --link, and links of docker compose
}

// Link is another container and its name in this one.
type Link struct{ ID, Name string }

// Presence is how others on a network find the container.
type Presence struct {
	Network string     // ID
	Names   []string   // in lower case; nil on the default network
	IP      netip.Addr // invalid before the first start
	Gateway netip.Addr // the host
}

// Has reports whether ip is an address of the container on one of its networks.
func (p Place) Has(ip netip.Addr) bool {
	return ip.IsValid() && (p.IP == ip || slices.ContainsFunc(p.Networks, func(n Presence) bool { return n.IP == ip }))
}

// Places returns all containers, the newest first.
func (d *Daemon) Places() []Place {
	var out []Place
	for _, c := range d.list() {
		i := c.Info()
		p := Place{ID: c.ID, Name: c.Name, Service: c.Service(), Project: i.Project, Image: i.Image, State: i.State, Shape: c.Config.Labels["bacon.ui.shape"], Hostname: cmp.Or(c.Config.Hostname, c.ID[:12])}
		// SERVICE:CONDITION:RESTART,…
		for s := range strings.SplitSeq(c.Config.Labels["com.docker.compose.depends_on"], ",") {
			if s, _, _ = strings.Cut(s, ":"); s != "" {
				p.Needs = append(p.Needs, s)
			}
		}
		d.mu.Lock()
		if d.sharedWithLocked(c) == c { // the address leads to the owner of the network
			p.IP = c.ip
		}
		for _, ep := range c.nets {
			n := d.networks[ep.networkID]
			if n == nil || !n.connects() {
				continue
			}
			pr := Presence{Network: n.ID, IP: ep.ip, Gateway: n.gateway()}
			if n.hasNames() {
				pr.Names = c.namesIn(ep)
			}
			p.Networks = append(p.Networks, pr)
			for _, l := range ep.Links {
				target, alias := parseLink(l)
				for _, o := range d.containers {
					if o.is(target) {
						p.Links = append(p.Links, Link{o.ID, strings.ToLower(alias)})
					}
				}
			}
		}
		d.mu.Unlock()
		out = append(out, p)
	}
	return out
}
