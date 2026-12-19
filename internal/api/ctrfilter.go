package api

import (
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
)

// ctrFilter is the filters of docker ps (GET /containers/json), as Docker
// has them: values of one filter are alternatives, filters all apply, and
// every label must match. A filter Docker does not know is an error.
type ctrFilter struct {
	f map[string][]string
	// before and since are the creation times of the containers named.
	before, since time.Time
	// ancestors are the image IDs that ancestor names.
	ancestors map[string]bool
}

var ctrFilters = map[string]bool{
	"ancestor": true, "before": true, "expose": true, "exited": true, "health": true, "id": true,
	"is-task": true, "isolation": true, "label": true, "name": true, "network": true,
	"publish": true, "since": true, "status": true, "volume": true,
}

func (s *Server) parseCtrFilter(r *http.Request) (*ctrFilter, error) {
	f, err := parseFilters(r.URL.Query().Get("filters"))
	if err != nil {
		return nil, badRequest("invalid filters: " + err.Error())
	}
	cf := &ctrFilter{f: f}
	for k, vals := range f {
		if !ctrFilters[k] {
			return nil, badRequest("invalid filter '" + k + "'")
		}
		switch k {
		case "before", "since":
			for _, v := range vals {
				c, err := s.D.Lookup(v)
				if err != nil {
					return nil, err
				}
				if k == "before" {
					cf.before = c.Created
				} else {
					cf.since = c.Created
				}
			}
		case "exited":
			for _, v := range vals {
				if _, err := strconv.Atoi(v); err != nil {
					return nil, badRequest("invalid filter 'exited=" + v + "'")
				}
			}
		case "status":
			for _, v := range vals {
				switch v {
				case "created", "restarting", "running", "removing", "paused", "exited", "dead":
				default:
					return nil, badRequest("invalid filter 'status=" + v + "'")
				}
			}
		case "ancestor":
			cf.ancestors = map[string]bool{}
			for _, v := range vals {
				if im, err := s.D.Store.Lookup(v); err == nil {
					cf.ancestors[im.ID] = true
				}
			}
		}
	}
	return cf, nil
}

// match reports whether c, in state, passes the filter.
func (cf *ctrFilter) match(c *Ctr, state string) bool {
	if cf == nil {
		return true
	}
	if !cf.before.IsZero() && !c.Created.Before(cf.before) || !cf.since.IsZero() && !c.Created.After(cf.since) {
		return false
	}
	for k, vals := range cf.f {
		if k == "before" || k == "since" {
			continue
		}
		ok := k == "label" // all labels must match, but one of other values
		for _, v := range vals {
			switch k {
			case "status":
				ok = ok || v == state
			case "health":
				c.mu.Lock()
				ok = ok || v == c.healthStatusLocked()
				c.mu.Unlock()
			case "name":
				ok = ok || strings.Contains(c.Name, strings.TrimPrefix(v, "/"))
			case "id":
				ok = ok || strings.HasPrefix(c.ID, v)
			case "label":
				ok = ok && hasLabel(merged(c.Image.Config.Config.Labels, c.Config.Labels), v)
			case "exited":
				c.mu.Lock()
				code := c.exitCode
				c.mu.Unlock()
				ok = ok || state == "exited" && strconv.Itoa(code) == v
			case "ancestor":
				ok = ok || cf.ancestors[c.Image.ID] || c.Config.Image == v || strings.HasPrefix(c.Image.ID, v) ||
					strings.HasPrefix(c.Image.ID, "sha256:"+v)
			case "network":
				ok = ok || c.onNetwork(v)
			case "volume":
				for _, m := range c.mounts {
					ok = ok || m.Volume != "" && m.Volume == v || path.Clean(m.Guest) == path.Clean(v)
				}
			case "publish":
				ok = ok || portMatches(v, func(port string) bool { _, has := c.Host.PortBindings[port]; return has })
			case "expose":
				ok = ok || portMatches(v, func(port string) bool {
					_, has := merged(c.Image.Config.Config.ExposedPorts, c.Config.ExposedPorts)[port]
					return has
				})
			case "is-task":
				ok = ok || !isTrue(v) // no swarm here
			case "isolation":
				ok = ok || v == "default"
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// onNetwork reports whether c is connected to the network named or with
// the ID (or a prefix of it).
func (c *Ctr) onNetwork(ref string) bool {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()
	for _, ep := range c.nets {
		if ep.ref == ref || ep.networkID != "" && strings.HasPrefix(ep.networkID, ref) {
			return true
		}
		if n := c.d.networks[ep.networkID]; n != nil && n.Name == ref {
			return true
		}
	}
	return false
}

// portMatches reports whether has is true for the port of a filter value,
// "80", "80/udp" or a range "8000-8080/tcp".
func portMatches(v string, has func(port string) bool) bool {
	ports, proto, _ := strings.Cut(v, "/")
	if proto == "" {
		proto = "tcp"
	}
	lo, hi, isRange := strings.Cut(ports, "-")
	a, err := strconv.Atoi(lo)
	if err != nil {
		return false
	}
	b := a
	if isRange {
		if b, err = strconv.Atoi(hi); err != nil || b < a {
			return false
		}
	}
	for p := a; p <= b; p++ {
		if has(strconv.Itoa(p) + "/" + proto) {
			return true
		}
	}
	return false
}
