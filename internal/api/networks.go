package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/shibukawa/bacon/internal/container"
)

// network is a network as recorded by the daemon. Every container has its own
// network stack; the networks decide which containers reach each other, by
// which addresses and by which names (see peers.go and ipam.go).
type network struct {
	ID      string
	Created time.Time
	builtin bool
	lastIP  netip.Addr // given out last, if it has a subnet of its own
	NetworkCreateRequest
}

type NetworkCreateRequest struct {
	Name       string
	Driver     string
	Internal   bool
	Attachable bool
	EnableIPv6 bool
	IPAM       *networkIPAM
	Options    map[string]string
	Labels     map[string]string
}

type networkIPAM struct {
	Driver  string
	Options map[string]string
	Config  []map[string]any
}

// EndpointConfig is how a container is connected to a network.
type EndpointConfig struct {
	Aliases []string `json:"Aliases"`
	// Links are names for other containers in this one: CONTAINER:ALIAS.
	Links []string `json:"Links,omitempty"`
	// IPAMConfig asks for a fixed address.
	IPAMConfig *EndpointIPAM `json:"IPAMConfig,omitempty"`
}

type EndpointIPAM struct {
	IPv4Address string `json:"IPv4Address,omitempty"`
}

// endpoint is a container's connection to a network.
type endpoint struct {
	ref       string // network name or ID as requested
	networkID string // "" if there was no such network yet
	// ip is assigned at start and stays until the container is removed, as
	// far as possible. Networks without a subnet of their own share one.
	ip netip.Addr
	EndpointConfig
}

func builtinNetworks() map[string]*network {
	nets := map[string]*network{}
	for name, driver := range map[string]string{"bridge": "bridge", "host": "host", "none": "null"} {
		n := &network{ID: container.NewID(), Created: time.Now(), builtin: true}
		n.Name, n.Driver = name, driver
		nets[n.ID] = n
	}
	return nets
}

// networkLocked finds a network by ID, name or ID prefix. The caller holds
// d.mu.
func (d *Daemon) networkLocked(ref string) (*network, error) {
	if n, ok := d.networks[ref]; ok {
		return n, nil
	}
	var found []*network
	for _, n := range d.networks {
		if n.Name == ref {
			return n, nil
		}
		if ref != "" && strings.HasPrefix(n.ID, ref) {
			found = append(found, n)
		}
	}
	switch len(found) {
	case 0:
		return nil, notFound("network " + ref + " not found")
	case 1:
		return found[0], nil
	}
	return nil, badRequest("network " + ref + " is ambiguous")
}

func (d *Daemon) createNetwork(req NetworkCreateRequest) (*network, error) {
	if strings.TrimSpace(req.Name) == "" {
		return nil, badRequest("invalid network name: name is empty")
	}
	if req.Driver == "" || req.Driver == "default" {
		req.Driver = "bridge"
	}
	n := &network{ID: container.NewID(), Created: time.Now(), NetworkCreateRequest: req}
	if err := n.checkIPAM(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	for _, o := range d.networks {
		if o.Name == n.Name {
			d.mu.Unlock()
			return nil, conflict("network with name " + n.Name + " already exists")
		}
	}
	if err := d.checkOverlapLocked(n); err != nil {
		d.mu.Unlock()
		return nil, err
	}
	d.networks[n.ID] = n
	if err := d.saveNetworksLocked(); err != nil {
		delete(d.networks, n.ID)
		d.mu.Unlock()
		return nil, err
	}
	d.mu.Unlock()
	d.event("network", "create", n.ID, map[string]string{"name": n.Name, "type": n.Driver})
	return n, nil
}

func (d *Daemon) removeNetwork(ref string) error {
	d.mu.Lock()
	n, err := d.networkLocked(ref)
	if err == nil && n.builtin {
		err = &apiError{403, n.Name + " is a pre-defined network and cannot be removed"}
	}
	if err == nil {
		if cs := d.connectedLocked(n); len(cs) > 0 {
			err = &apiError{403, fmt.Sprintf("error while removing network: network %s has active endpoints (name:%q id:%q)", n.Name, cs[0].Name, cs[0].ID[:12])}
		}
	}
	if err != nil {
		d.mu.Unlock()
		return err
	}
	delete(d.networks, n.ID)
	if err := d.saveNetworksLocked(); err != nil {
		d.networks[n.ID] = n
		d.mu.Unlock()
		return err
	}
	d.mu.Unlock()
	d.event("network", "destroy", n.ID, map[string]string{"name": n.Name, "type": n.Driver})
	return nil
}

// connectedLocked returns the running containers on a network.
func (d *Daemon) connectedLocked(n *network) []*Ctr {
	var out []*Ctr
	for _, c := range d.containers {
		for _, ep := range c.nets {
			if ep.networkID == n.ID && c.up.Load() {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

// endpointsLocked returns the networks a new container asks for. As in
// Docker, an unknown network is reported at start only (the CLI takes a 404
// at creation for a missing image).
func (d *Daemon) endpointsLocked(host HostConfig, cfg NetworkingConfig) []endpoint {
	var eps []endpoint
	add := func(ref string, ec EndpointConfig) {
		if ref == "" || ref == "default" {
			ref = "bridge"
		}
		ep := endpoint{ref: ref, EndpointConfig: ec}
		if n, err := d.networkLocked(ref); err == nil {
			ep.networkID = n.ID
		}
		for i, o := range eps {
			if o.ref == ref || o.networkID != "" && o.networkID == ep.networkID {
				eps[i].Aliases = append(o.Aliases, ec.Aliases...)
				eps[i].Links = append(o.Links, ec.Links...)
				if ec.IPAMConfig != nil {
					eps[i].IPAMConfig = ec.IPAMConfig
				}
				return
			}
		}
		eps = append(eps, ep)
	}
	if _, ok := host.sharesNetwork(); ok {
		return nil
	}
	add(host.NetworkMode, EndpointConfig{Links: host.Links})
	refs := make([]string, 0, len(cfg.EndpointsConfig))
	for ref := range cfg.EndpointsConfig {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	for _, ref := range refs {
		var ec EndpointConfig
		if p := cfg.EndpointsConfig[ref]; p != nil {
			ec = *p
		}
		add(ref, ec)
	}
	return eps
}

// attachNetworks marks the container as using its networks, if all of them
// exist. One that was removed and created again is found by its name.
func (d *Daemon) attachNetworks(c *Ctr) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, ep := range c.nets {
		if _, ok := d.networks[ep.networkID]; ok {
			continue
		}
		n, err := d.networkLocked(ep.ref)
		if err != nil {
			return err
		}
		c.nets[i].networkID = n.ID
	}
	if _, ok := c.Host.sharesNetwork(); ok {
		o, err := d.netOwnerLocked(c)
		if err != nil {
			return err
		}
		d.releaseIPsLocked(c)
		c.ip = o.ip
	} else if err := d.assignIPsLocked(c); err != nil {
		return err
	}
	c.up.Store(true)
	return nil
}

func (d *Daemon) connect(ref string, c *Ctr, ec EndpointConfig) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, err := d.networkLocked(ref)
	if err != nil {
		return err
	}
	if _, ok := c.Host.sharesNetwork(); ok {
		return &apiError{403, "container sharing network namespace with another container or host cannot be connected to any other network"}
	}
	for _, ep := range c.nets {
		if ep.networkID == n.ID {
			return &apiError{403, fmt.Sprintf("endpoint with name %s already exists in network %s", c.Name, n.Name)}
		}
	}
	ep := endpoint{ref: n.Name, networkID: n.ID, EndpointConfig: ec}
	if _, err := n.fixedIP(ec); err != nil {
		return err
	}
	if c.up.Load() {
		if err := d.assignIPLocked(c, n, &ep); err != nil {
			return err
		}
	}
	c.nets = append(c.nets, ep)
	d.updatePeersLocked()
	return nil
}

func (d *Daemon) disconnect(ref string, c *Ctr) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, err := d.networkLocked(ref)
	if err != nil {
		return err
	}
	for i, ep := range c.nets {
		if ep.networkID == n.ID {
			c.nets = append(c.nets[:i:i], c.nets[i+1:]...)
			d.releaseUnusedIPsLocked(c)
			d.updatePeersLocked()
			return nil
		}
	}
	return &apiError{403, fmt.Sprintf("container %s is not connected to network %s", c.ID, n.Name)}
}

// networkMode is HostConfig.NetworkMode as shown by docker ps.
func (c *Ctr) networkMode() string {
	if m := c.Host.NetworkMode; m != "" && m != "default" {
		return m
	}
	return "bridge"
}

// networksInfo is NetworkSettings.Networks of docker ps and inspect.
func (c *Ctr) networksInfo() map[string]any {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()
	out := map[string]any{}
	for _, ep := range c.nets {
		name := ep.ref
		ip, gw, bits := "", "", 0
		if n, ok := c.d.networks[ep.networkID]; ok {
			name = n.Name
			if n.connects() {
				if gw = n.gateway().String(); c.up.Load() && ep.ip.IsValid() {
					ip, bits = ep.ip.String(), n.subnet().Bits()
				}
			}
		}
		out[name] = map[string]any{"NetworkID": ep.networkID, "IPAddress": ip, "IPPrefixLen": bits, "Gateway": gw, "Aliases": ep.Aliases, "IPAMConfig": ep.IPAMConfig}
	}
	return out
}

// ---- HTTP ----

// info is the network as the API shows it; list results have no containers.
func (n *network) info(containers []*Ctr) map[string]any {
	ipam := networkIPAM{Driver: "default", Config: []map[string]any{}}
	if n.connects() {
		ipam.Config = []map[string]any{{"Subnet": n.subnet().String(), "Gateway": n.gateway().String()}}
	}
	if n.IPAM != nil {
		if n.IPAM.Driver != "" {
			ipam.Driver = n.IPAM.Driver
		}
		ipam.Options = n.IPAM.Options
		if len(n.IPAM.Config) > 0 {
			ipam.Config = n.IPAM.Config
		}
	}
	cs := map[string]any{}
	for _, c := range containers {
		ip := ""
		for _, ep := range c.nets {
			if ep.networkID == n.ID && ep.ip.IsValid() {
				ip = netip.PrefixFrom(ep.ip, n.subnet().Bits()).String()
			}
		}
		cs[c.ID] = map[string]string{"Name": c.Name, "EndpointID": "", "MacAddress": "", "IPv4Address": ip, "IPv6Address": ""}
	}
	return map[string]any{
		"Name": n.Name, "Id": n.ID, "Created": n.Created.Format(time.RFC3339Nano), "Scope": "local", "Driver": n.Driver,
		"EnableIPv4": true, "EnableIPv6": n.EnableIPv6, "Internal": n.Internal, "Attachable": n.Attachable, "Ingress": false,
		"IPAM": ipam, "Containers": cs, "Options": notNil(n.Options), "Labels": notNil(n.Labels),
	}
}

func (s *Server) networksList(w http.ResponseWriter, r *http.Request) {
	filters, err := parseFilters(r.URL.Query().Get("filters"))
	if err != nil {
		writeErr(w, badRequest("invalid filters: "+err.Error()))
		return
	}
	s.D.mu.Lock()
	defer s.D.mu.Unlock()
	nets := []*network{}
	for _, n := range s.D.networks {
		ok, err := matchResource(filters, n.Labels, func(k, v string) (bool, bool) {
			switch k {
			case "name":
				return strings.Contains(n.Name, v), true
			case "id":
				return strings.HasPrefix(n.ID, v), true
			case "driver":
				return n.Driver == v, true
			case "scope":
				return v == "local", true
			case "type":
				return v == "builtin" && n.builtin || v == "custom" && !n.builtin, true
			case "dangling":
				return isTrue(v) == (!n.builtin && len(s.D.connectedLocked(n)) == 0), true
			}
			return false, false
		})
		if err != nil {
			writeErr(w, err)
			return
		}
		if ok {
			nets = append(nets, n)
		}
	}
	sort.Slice(nets, func(i, j int) bool { return nets[i].Name < nets[j].Name })
	out := []any{}
	for _, n := range nets {
		out = append(out, n.info(nil))
	}
	writeJSON(w, 200, out)
}

func (s *Server) networkInspect(w http.ResponseWriter, r *http.Request) {
	s.D.mu.Lock()
	defer s.D.mu.Unlock()
	n, err := s.D.networkLocked(r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, n.info(s.D.connectedLocked(n)))
}

func (s *Server) networkCreate(w http.ResponseWriter, r *http.Request) {
	var req NetworkCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, badRequest(err.Error()))
		return
	}
	n, err := s.D.createNetwork(req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 201, map[string]any{"Id": n.ID, "Warning": ""})
}

func (s *Server) networkDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.D.removeNetwork(r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(204)
}

func (s *Server) networkConnect(w http.ResponseWriter, r *http.Request) {
	s.networkEndpoint(w, r, s.D.connect)
}

func (s *Server) networkDisconnect(w http.ResponseWriter, r *http.Request) {
	s.networkEndpoint(w, r, func(ref string, c *Ctr, _ EndpointConfig) error { return s.D.disconnect(ref, c) })
}

func (s *Server) networkEndpoint(w http.ResponseWriter, r *http.Request, f func(string, *Ctr, EndpointConfig) error) {
	var req struct {
		Container      string
		EndpointConfig EndpointConfig
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, badRequest(err.Error()))
		return
	}
	c, err := s.D.Lookup(req.Container)
	if err == nil {
		err = f(r.PathValue("id"), c, req.EndpointConfig)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	c.update()
	w.WriteHeader(200)
}

// ---- filters ----

func isTrue(v string) bool { return v == "1" || v == "true" }

// hasLabel matches "key" or "key=value".
func hasLabel(labels map[string]string, want string) bool {
	k, v, hasV := strings.Cut(want, "=")
	got, ok := labels[k]
	return ok && (!hasV || got == v)
}

// matchResource applies the filters of a network or volume list: all labels
// must match, and one of the values of each other filter. match reports
// whether the value matches and whether it knows the filter.
func matchResource(filters map[string][]string, labels map[string]string, match func(k, v string) (ok, known bool)) (bool, error) {
	all := true
	for k, vals := range filters {
		ok := k == "label" || len(vals) == 0
		for _, v := range vals {
			if k == "label" {
				ok = ok && hasLabel(labels, v)
				continue
			}
			m, known := match(k, v)
			if !known {
				return false, badRequest("invalid filter '" + k + "'")
			}
			ok = ok || m
		}
		all = all && ok
	}
	return all, nil
}
