package api

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
)

// Networks without a subnet of their own share containerNet, and a container
// has a single address for all of them. On a network with a subnet it has
// another address there, which can be fixed.

var (
	containerNet = netip.MustParsePrefix("10.89.0.0/16")
	gatewayAddr  = netip.MustParseAddr(gatewayIP)
)

const gatewayIP = "10.89.255.254" // host.docker.internal

// GatewayIP is the address of the host in containers. Networks with a subnet
// have another one too, see Presence.
const GatewayIP = gatewayIP

// ipamPool returns the IPv4 entry of the IPAM configuration, if any, and its
// masked subnet.
func (n *network) ipamPool() (map[string]any, netip.Prefix) {
	if n.IPAM == nil || !n.connects() {
		return nil, netip.Prefix{}
	}
	for _, c := range n.IPAM.Config {
		s, _ := c["Subnet"].(string)
		if p, err := netip.ParsePrefix(s); err == nil && p.Addr().Is4() {
			return c, p.Masked()
		}
	}
	return nil, netip.Prefix{}
}

// subnet is where the containers on the network have their addresses.
func (n *network) subnet() netip.Prefix {
	if _, p := n.ipamPool(); p.IsValid() {
		return p
	}
	return containerNet
}

// gateway is the address of the host on the network.
func (n *network) gateway() netip.Addr {
	c, p := n.ipamPool()
	if !p.IsValid() {
		return gatewayAddr
	}
	s, _ := c["Gateway"].(string)
	if a, err := netip.ParseAddr(s); err == nil {
		return a
	}
	return p.Addr().Next()
}

// ipRange is the part of the subnet for addresses that are not fixed.
func (n *network) ipRange() netip.Prefix {
	c, p := n.ipamPool()
	s, _ := c["IPRange"].(string)
	if r, err := netip.ParsePrefix(s); err == nil {
		return r.Masked()
	}
	if p.IsValid() {
		return p
	}
	return containerNet
}

// auxAddrs are addresses that the user keeps for other purposes.
func (n *network) auxAddrs() []netip.Addr {
	c, _ := n.ipamPool()
	m, _ := c["AuxiliaryAddresses"].(map[string]any)
	var out []netip.Addr
	for _, v := range m {
		s, _ := v.(string)
		if a, err := netip.ParseAddr(s); err == nil {
			out = append(out, a)
		}
	}
	return out
}

// checkIPAM refuses settings that could not be followed. IPv6 is ignored.
func (n *network) checkIPAM() error {
	if n.IPAM == nil {
		return nil
	}
	v4 := 0
	for _, c := range n.IPAM.Config {
		s, _ := c["Subnet"].(string)
		if s == "" {
			continue
		}
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return badRequest("invalid network config: invalid subnet " + s)
		}
		if !p.Addr().Is4() {
			continue
		}
		if v4++; v4 > 1 {
			return badRequest("invalid network config: bacon supports one IPv4 subnet per network")
		}
		if p.Bits() > 30 {
			return badRequest("invalid network config: subnet " + s + " is too small")
		}
		p = p.Masked()
		if s, _ := c["Gateway"].(string); s != "" {
			if a, err := netip.ParseAddr(s); err != nil || !p.Contains(a) {
				return badRequest(fmt.Sprintf("invalid network config: gateway %s is not in subnet %s", s, p))
			}
		}
		if s, _ := c["IPRange"].(string); s != "" {
			if r, err := netip.ParsePrefix(s); err != nil || r.Bits() < p.Bits() || !p.Contains(r.Addr()) {
				return badRequest(fmt.Sprintf("invalid network config: range %s is not in subnet %s", s, p))
			}
		}
	}
	return nil
}

// checkOverlapLocked refuses a subnet that another network uses. The caller
// holds d.mu.
func (d *Daemon) checkOverlapLocked(n *network) error {
	_, p := n.ipamPool()
	if !p.IsValid() {
		return nil
	}
	if p.Overlaps(containerNet) {
		return &apiError{403, fmt.Sprintf("invalid pool request: subnet %s overlaps with %s, which networks without a subnet use", p, containerNet)}
	}
	for _, o := range d.networks {
		if _, op := o.ipamPool(); op.IsValid() && op.Overlaps(p) {
			return &apiError{403, fmt.Sprintf("invalid pool request: Pool overlaps with other one on this address space (network %s has %s)", o.Name, op)}
		}
	}
	return nil
}

// fixedIP returns the address that ec asks for; invalid if none.
func (n *network) fixedIP(ec EndpointConfig) (netip.Addr, error) {
	if ec.IPAMConfig == nil || ec.IPAMConfig.IPv4Address == "" {
		return netip.Addr{}, nil
	}
	s := ec.IPAMConfig.IPv4Address
	a, err := netip.ParseAddr(s)
	if err != nil || !a.Is4() {
		return a, badRequest("invalid IPv4 address: " + s)
	}
	_, p := n.ipamPool()
	if !p.IsValid() {
		return a, badRequest("user specified IP address is supported only when connecting to networks with user configured subnets")
	}
	if !p.Contains(a) || a == p.Addr() || !p.Contains(a.Next()) {
		return a, badRequest(fmt.Sprintf("invalid endpoint settings: %s is not a container address in subnet %s", s, p))
	}
	if a == n.gateway() {
		return a, &apiError{403, "Address already in use: " + s + " is the gateway of network " + n.Name}
	}
	return a, nil
}

// assignIPsLocked gives the container an address on each of its networks. It
// keeps those that it has. The caller holds d.mu.
func (d *Daemon) assignIPsLocked(c *Ctr) error {
	var main endpoint
	for i := range c.nets {
		if err := d.assignIPLocked(c, d.networks[c.nets[i].networkID], &c.nets[i]); err != nil {
			return err
		}
	}
	if len(c.nets) > 0 {
		main = c.nets[0]
	} else if err := d.assignIPLocked(c, &network{}, &main); err != nil { // NetworkMode container:
		return err
	}
	c.ip = main.ip
	d.releaseUnusedIPsLocked(c)
	return nil
}

// assignIPLocked gives the container an address on network n, for ep.
func (d *Daemon) assignIPLocked(c *Ctr, n *network, ep *endpoint) error {
	fixed, err := n.fixedIP(ep.EndpointConfig)
	if err != nil {
		return err
	}
	if fixed.IsValid() {
		if o := d.ips[fixed]; o != nil && o != c {
			if o.up.Load() {
				return &apiError{403, fmt.Sprintf("Address already in use: %s (container %s)", fixed, o.Name)}
			}
			// Like in Docker, stopped containers do not keep an address.
			for i := range o.nets {
				if o.nets[i].ip == fixed {
					o.nets[i].ip = netip.Addr{}
				}
			}
		}
		d.ips[fixed], ep.ip = c, fixed
		return nil
	}
	subnet := n.subnet()
	if d.ips[ep.ip] == c && subnet.Contains(ep.ip) {
		return nil
	}
	last := &n.lastIP
	if subnet == containerNet {
		for a, o := range d.ips {
			if o == c && containerNet.Contains(a) {
				ep.ip = a
				return nil
			}
		}
		last = &d.lastIP
	}
	reserved := map[netip.Addr]bool{subnet.Addr(): true, n.gateway(): true}
	if subnet == containerNet {
		reserved[subnet.Addr().Next()] = true
	}
	for _, a := range n.auxAddrs() {
		reserved[a] = true
	}
	for _, o := range d.containers { // not started yet, or it would be in d.ips
		for _, oep := range o.nets {
			if oep.networkID != "" && oep.networkID == n.ID {
				if a, err := n.fixedIP(oep.EndpointConfig); err == nil && a.IsValid() {
					reserved[a] = true
				}
			}
		}
	}
	r := n.ipRange()
	ip := *last
	// Enough to get past all addresses that are not free.
	for range len(d.ips) + len(reserved) + 3 {
		// Not the one that was just released: others may still know it.
		if ip = ip.Next(); !r.Contains(ip) {
			ip = r.Addr()
		}
		if d.ips[ip] == nil && !reserved[ip] && subnet.Contains(ip.Next()) { // the last one is for broadcasts
			d.ips[ip], *last, ep.ip = c, ip, ip
			return nil
		}
	}
	return &apiError{403, "no available IPv4 addresses on network " + n.Name}
}

// releaseUnusedIPsLocked releases addresses on networks that the container
// left. A running one keeps its main address.
func (d *Daemon) releaseUnusedIPsLocked(c *Ctr) {
	maps.DeleteFunc(d.ips, func(a netip.Addr, o *Ctr) bool {
		return o == c && a != c.ip && !slices.ContainsFunc(c.nets, func(ep endpoint) bool { return ep.ip == a })
	})
}

// releaseIPsLocked releases all addresses of a container that ended for good.
func (d *Daemon) releaseIPsLocked(c *Ctr) {
	c.ip = netip.Addr{}
	for i := range c.nets {
		c.nets[i].ip = netip.Addr{}
	}
	maps.DeleteFunc(d.ips, func(_ netip.Addr, o *Ctr) bool { return o == c })
}
