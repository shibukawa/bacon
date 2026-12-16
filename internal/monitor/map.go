package monitor

import (
	"cmp"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/shibukawa/bacon/internal/api"
)

// MapNode is a place on the map: a service with all its containers, or
// something outside of them.
type MapNode struct {
	Key, Name string
	Project   string
	Shape     string   // app, db, cache, queue, gate; caller or cloud outside
	State     string   `json:",omitempty"` // running if one of the containers is
	IDs       []string `json:",omitempty"` // of the containers
}

// MapRoad is a connection between two places.
type MapRoad struct {
	From, To string
	Seen     bool // in traces; else it is only declared
}

const maxRoads = 2000 // remembered beyond the traces

func placeKey(project, service string) string { return project + "/" + service }

func (o origin) key() string {
	if o.ID == "" {
		return externalKey + "app:" + o.Name + "@" + o.Project
	}
	return placeKey(o.Project, o.Name)
}

// atlas knows the places of the containers.
type atlas struct {
	places []api.Place
	nodes  map[string]*MapNode
	ports  map[int]string // published on the host
	id     string         // changes with what resolve returns
}

func newAtlas(places []api.Place, ports func(id string) []api.Port) *atlas {
	a := &atlas{places: places, nodes: map[string]*MapNode{}, ports: map[int]string{}}
	for _, p := range places {
		k := placeKey(p.Project, p.Service)
		n := a.nodes[k]
		if n == nil { // the newest container decides about the looks
			n = &MapNode{Key: k, Name: p.Service, Project: p.Project, Shape: shape(p.Image), State: p.State}
			if slices.Contains([]string{"app", "db", "cache", "queue", "gate"}, p.Shape) {
				n.Shape = p.Shape
			}
			a.nodes[k] = n
		}
		n.IDs = append(n.IDs, p.ID)
		if p.State == "running" {
			n.State = p.State
		}
		for _, l := range ports(p.ID) {
			if l.Proto == "tcp" {
				a.ports[l.HostPort] = k
			}
		}
		a.id += fmt.Sprint(p.ID, p.IP, p.Networks, p.Links)
	}
	a.id += fmt.Sprint(a.ports)
	return a
}

const externalKey = "x:" // SHAPE:NAME@PROJECT

// resolve is a resolver. Each project has its own outside.
func (a *atlas) resolve(from string, p peer) string {
	project, _, _ := strings.Cut(from, "/")
	outside := strings.HasPrefix(from, externalKey) // a program on the host, see sender
	if outside {
		project = from[strings.LastIndexByte(from, '@')+1:]
	}
	addr := strings.TrimSuffix(strings.ToLower(strings.Trim(p.addr, "[]")), ".")
	if h, port, ok := strings.Cut(addr, ":"); ok && !strings.Contains(port, ":") { // old conventions
		addr = h
		if n, err := strconv.Atoi(port); err == nil && p.port == 0 {
			p.port = n
		}
	}
	ip, err := netip.ParseAddr(addr)
	ip = ip.Unmap()
	switch {
	case addr == "":
		if p.system == "" {
			return ""
		}
		addr = p.system
	case addr == "localhost" || err == nil && ip.IsLoopback():
		if outside {
			return a.ports[p.port]
		}
		return "" // the container itself
	case addr == "host.docker.internal" || addr == "gateway.docker.internal" || addr == api.GatewayIP || a.isGateway(ip):
		if k := a.ports[p.port]; k != "" {
			return other(k, from)
		}
		addr = "host"
		if p.port != 0 {
			addr += ":" + strconv.Itoa(p.port)
		}
	default:
		if k := a.find(from, addr, ip); k != "" {
			return other(k, from)
		}
	}
	s := shape(p.system)
	if s == "app" {
		s = "cloud"
	}
	return externalKey + s + ":" + addr + "@" + project
}

// isGateway reports whether ip is the host on a network with a subnet.
func (a *atlas) isGateway(ip netip.Addr) bool {
	return ip.IsValid() && slices.ContainsFunc(a.places, func(p api.Place) bool {
		return slices.ContainsFunc(p.Networks, func(n api.Presence) bool { return n.Gateway == ip })
	})
}

func other(k, from string) string {
	if k == from {
		return ""
	}
	return k
}

// find looks for a container by the name or address that from knows it by.
func (a *atlas) find(from, addr string, ip netip.Addr) string {
	var nets, known = map[string]bool{}, false
	for _, p := range a.places {
		if placeKey(p.Project, p.Service) != from {
			continue
		}
		known = true
		for _, n := range p.Networks {
			nets[n.Network] = true
		}
		for _, l := range p.Links {
			if l.Name != addr {
				continue
			}
			for _, o := range a.places {
				if o.ID == l.ID {
					return placeKey(o.Project, o.Service)
				}
			}
		}
	}
	for _, p := range a.places {
		for _, n := range p.Networks {
			// The sender may be gone. Then its networks are not known.
			if (nets[n.Network] || !known) && (slices.Contains(n.Names, addr) || p.Has(ip)) {
				return placeKey(p.Project, p.Service)
			}
		}
	}
	return ""
}

// mapView is what the page draws.
type mapView struct {
	Version int64 // for the next request
	Nodes   []*MapNode
	Roads   []MapRoad
	Moves   []Moves  // of the traces that changed since the version, the oldest first
	More    int      // new ones of them that are not in Moves
	Left    []string `json:",omitempty"` // IDs of those that are health checks and left out
}

const (
	maxMoves = 20 // in one answer
	maxLeft  = 200
)

func (s *Server) atlas() *atlas {
	return newAtlas(s.hub.d.Places(), func(id string) []api.Port {
		h := s.hub.get(id)
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.ports
	})
}

// draw returns the map. since < 0 asks for no moves. Health checks, and the
// roads that only they use, are left out unless health is set.
func (t *traces) draw(a *atlas, since int64, health bool) mapView {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.atlas != a.id { // names may mean something else now
		for e := t.order.Front(); e != nil; e = e.Next() {
			e.Value.(*trace).seen = nil
		}
		t.atlas = a.id
	}
	v := mapView{Version: t.version, Nodes: []*MapNode{}, Roads: []MapRoad{}, Moves: []Moves{}}
	seen := map[road]bool{}
	for r, real := range t.roads {
		if real || health {
			seen[r] = true
		}
	}
	for e := t.order.Back(); e != nil; e = e.Prev() {
		tr := e.Value.(*trace)
		fresh := since >= 0 && tr.changed > since
		hide := tr.summary().Health && !health
		if hide && fresh && len(v.Left) < maxLeft {
			v.Left = append(v.Left, tr.id)
		}
		if tr.seen == nil || fresh {
			m := tr.moves(a.resolve)
			t.flows.carry(&m, a)
			tr.seen = append([]road{}, m.roads()...)
			m.New = tr.first > since
			if hide {
				// Only for the roads, when they are asked for.
			} else if fresh && len(v.Moves) < maxMoves {
				v.Moves = append(v.Moves, m)
			} else if fresh && m.New {
				v.More++
			}
		}
		if hide {
			continue
		}
		for _, r := range tr.seen {
			seen[r] = true
		}
	}
	slices.Reverse(v.Moves)
	for _, r := range t.flows.roads(a) { // also of programs without traces
		seen[r] = true
	}

	used := map[string]bool{}
	for r := range seen {
		if !a.known(r.from) || !a.known(r.to) {
			continue // the containers are gone
		}
		v.Roads = append(v.Roads, MapRoad{r.from, r.to, true})
		used[r.from], used[r.to] = true, true
	}
	for _, p := range a.places {
		from := placeKey(p.Project, p.Service)
		declare := func(to string) {
			r := road{from, to}
			if a.nodes[to] != nil && from != to && !seen[r] {
				seen[r] = true
				v.Roads = append(v.Roads, MapRoad{from, to, false})
			}
		}
		for _, n := range p.Needs {
			declare(placeKey(p.Project, n))
		}
		for _, l := range p.Links {
			for _, o := range a.places {
				if o.ID == l.ID {
					declare(placeKey(o.Project, o.Service))
				}
			}
		}
	}
	// Projects of which nothing runs or was seen are left out.
	live := map[string]bool{}
	for _, n := range a.nodes {
		if n.State == "running" || used[n.Key] {
			live[n.Project] = true
		}
	}
	for k, n := range a.nodes {
		if live[n.Project] && (n.State != "" || used[k]) {
			v.Nodes = append(v.Nodes, n)
		}
	}
	v.Roads = slices.DeleteFunc(v.Roads, func(r MapRoad) bool { return !live[a.nodes[r.From].Project] })
	slices.SortFunc(v.Nodes, func(a, b *MapNode) int {
		return cmp.Or(cmp.Compare(a.Project, b.Project), cmp.Compare(a.Key, b.Key))
	})
	slices.SortFunc(v.Roads, func(a, b MapRoad) int { return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To)) })
	return v
}

// known reports whether a place exists and adds those outside.
func (a *atlas) known(k string) bool {
	if a.nodes[k] != nil {
		return true
	}
	if project, ok := strings.CutPrefix(k, outsideKey); ok {
		a.nodes[k] = &MapNode{Key: k, Name: "Outside", Project: project, Shape: "caller"}
		return true
	}
	if rest, ok := strings.CutPrefix(k, externalKey); ok {
		shape, rest, _ := strings.Cut(rest, ":")
		i := strings.LastIndexByte(rest, '@')
		a.nodes[k] = &MapNode{Key: k, Name: rest[:i], Project: rest[i+1:], Shape: shape}
		return true
	}
	return false
}

func (s *Server) drawMap(w http.ResponseWriter, r *http.Request) error {
	since, err := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	if err != nil {
		since = -1
	}
	return reply(w, s.traces.draw(s.atlas(), since, showHealth(r)))
}

// moves sends the way of one trace, for playing it again.
func (s *Server) moves(w http.ResponseWriter, r *http.Request) error {
	a := s.atlas()
	s.traces.mu.Lock()
	e := s.traces.byID[r.PathValue("id")]
	if e == nil {
		s.traces.mu.Unlock()
		fail(w, 404, "no such trace")
		return nil
	}
	m := e.Value.(*trace).moves(a.resolve)
	s.traces.flows.carry(&m, a)
	s.traces.mu.Unlock()
	return reply(w, m)
}
