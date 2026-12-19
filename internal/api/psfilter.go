package api

import (
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/shibukawa/bacon/internal/image"
)

// The filters of docker ps (GET /containers/json), as documented for the
// Docker Engine API. Unknown filters are an error, as in Docker.

// psFilter is the parsed filters of a container list. Labels must all match;
// of the values of each other filter, one must match.
type psFilter struct {
	raw       map[string][]string
	ancestors [][]string // the layers of each ancestor image that exists
	before    *Ctr
	since     *Ctr
	names     []*regexp.Regexp
}

var psStates = []string{"created", "restarting", "running", "removing", "paused", "exited", "dead"}

// parsePsFilter checks the filters and resolves the images and containers
// they name.
func (d *Daemon) parsePsFilter(f map[string][]string) (*psFilter, error) {
	pf := &psFilter{raw: f}
	for k, vals := range f {
		switch k {
		case "id", "label", "volume", "network", "isolation":
		case "name":
			for _, v := range vals {
				re, err := regexp.Compile(v)
				if err != nil {
					re = regexp.MustCompile(regexp.QuoteMeta(v))
				}
				pf.names = append(pf.names, re)
			}
		case "status":
			for _, v := range vals {
				if !slices.Contains(psStates, v) {
					return nil, badRequest("invalid filter 'status=" + v + "'")
				}
			}
		case "health":
			for _, v := range vals {
				if !slices.Contains([]string{healthStarting, healthHealthy, healthUnhealthy, healthNone}, v) {
					return nil, badRequest("invalid filter 'health=" + v + "'")
				}
			}
		case "exited":
			for _, v := range vals {
				if _, err := strconv.Atoi(v); err != nil {
					return nil, badRequest("invalid filter 'exited=" + v + "'")
				}
			}
		case "is-task":
			for _, v := range vals {
				if v != "true" && v != "false" {
					return nil, badRequest("invalid filter 'is-task=" + v + "'")
				}
			}
		case "publish", "expose":
			for _, v := range vals {
				if _, _, _, err := parsePortFilter(v); err != nil {
					return nil, badRequest("invalid filter '" + k + "=" + v + "': " + err.Error())
				}
			}
		case "ancestor":
			for _, v := range vals {
				if im, err := d.Store.Lookup(v); err == nil && len(im.Config.RootFS.DiffIDs) > 0 {
					pf.ancestors = append(pf.ancestors, im.Config.RootFS.DiffIDs)
				}
			}
		case "before", "since":
			for _, v := range vals {
				c, err := d.Lookup(v)
				if err != nil {
					return nil, err
				}
				if k == "before" {
					pf.before = c
				} else {
					pf.since = c
				}
			}
		default:
			return nil, badRequest("invalid filter '" + k + "'")
		}
	}
	return pf, nil
}

// parsePortFilter reads PORT[/PROTO] or FIRST-LAST[/PROTO].
func parsePortFilter(v string) (first, last int, proto string, err error) {
	ports, proto, _ := strings.Cut(v, "/")
	if proto == "" {
		proto = "tcp"
	}
	a, b, isRange := strings.Cut(ports, "-")
	if first, err = strconv.Atoi(a); err != nil {
		return 0, 0, "", err
	}
	last = first
	if isRange {
		if last, err = strconv.Atoi(b); err != nil {
			return 0, 0, "", err
		}
	}
	return first, last, proto, nil
}

// matchPort reports whether one of the ports ("80/tcp") is in the filter.
func matchPort(ports map[string]bool, v string) bool {
	first, last, proto, err := parsePortFilter(v)
	if err != nil {
		return false
	}
	for p := range ports {
		n, pr, _ := strings.Cut(p, "/")
		pn, err := strconv.Atoi(n)
		if err == nil && pn >= first && pn <= last && proto == cmpOr(pr, "tcp") {
			return true
		}
	}
	return false
}

func cmpOr(a, b string) string {
	if a == "" {
		return b
	}
	return a
}

// isDescendant reports whether an image with layers has all the layers of
// the ancestor first: it is the ancestor or was built from it.
func isDescendant(layers, ancestor []string) bool {
	return len(layers) >= len(ancestor) && slices.Equal(layers[:len(ancestor)], ancestor)
}

// match reports whether a container in the state passes the filters.
func (pf *psFilter) match(c *Ctr, state string) bool {
	if pf == nil {
		return true
	}
	if pf.before != nil && !c.Created.Before(pf.before.Created) {
		return false
	}
	if pf.since != nil && !c.Created.After(pf.since.Created) {
		return false
	}
	c.mu.Lock()
	exitCode, health := c.exitCode, c.healthStatusLocked()
	c.mu.Unlock()
	for k, vals := range pf.raw {
		if len(vals) == 0 {
			continue
		}
		var ok bool
		switch k {
		case "label":
			labels := merged(c.Image.Config.Config.Labels, c.Config.Labels)
			ok = true
			for _, v := range vals {
				ok = ok && hasLabel(labels, v)
			}
		case "before", "since", "isolation":
			ok = true
		case "name":
			for _, re := range pf.names {
				ok = ok || re.MatchString("/"+c.Name)
			}
		case "ancestor":
			for _, v := range vals {
				ok = ok || c.Config.Image == v || image.NormalizeName(c.Config.Image) == image.NormalizeName(v) ||
					strings.HasPrefix(strings.TrimPrefix(c.Image.ID, "sha256:"), strings.TrimPrefix(v, "sha256:"))
			}
			for _, layers := range pf.ancestors {
				ok = ok || isDescendant(c.Image.Config.RootFS.DiffIDs, layers)
			}
		default:
			for _, v := range vals {
				ok = ok || pf.matchOne(c, k, v, state, exitCode, health)
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

func (pf *psFilter) matchOne(c *Ctr, k, v, state string, exitCode int, health string) bool {
	switch k {
	case "id":
		return strings.HasPrefix(c.ID, v)
	case "status":
		return v == state
	case "health":
		return v == health
	case "exited":
		n, _ := strconv.Atoi(v)
		return state == "exited" && exitCode == n
	case "is-task":
		return v == "false"
	case "volume":
		for _, m := range c.mounts {
			if m.Volume == v || path.Clean(m.Guest) == path.Clean(v) || m.Host == v {
				return true
			}
		}
	case "network":
		c.d.mu.Lock()
		defer c.d.mu.Unlock()
		for _, ep := range c.nets {
			n := c.d.networks[ep.networkID]
			if ep.ref == v || ep.networkID != "" && strings.HasPrefix(ep.networkID, v) || n != nil && n.Name == v {
				return true
			}
		}
	case "publish":
		ports := map[string]bool{}
		for p := range c.portBindings() {
			ports[p] = true
		}
		return matchPort(ports, v)
	case "expose":
		ports := map[string]bool{}
		for p := range merged(c.Image.Config.Config.ExposedPorts, c.Config.ExposedPorts) {
			ports[p] = true
		}
		return matchPort(ports, v)
	}
	return false
}
