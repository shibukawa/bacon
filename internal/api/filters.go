package api

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shibukawa/bacon/internal/image"
)

// containerFilter decides which containers docker ps shows. Filters of
// different kinds must all match; of several values of one kind, one must,
// but all labels.
type containerFilter struct {
	raw           map[string][]string
	names, ids    []*regexp.Regexp
	exited        []int
	ports         map[string]map[string]bool // "publish" and "expose": port/proto
	ancestors     []*image.Image
	before, since time.Time
	none          bool // nothing can match
	all           bool // also those that do not run
}

var containerStates = []string{"created", "running", "paused", "restarting", "removing", "exited", "dead"}

func invalidFilter(k, v string) error { return badRequest(fmt.Sprintf("invalid filter '%s=%s'", k, v)) }

func (d *Daemon) containerFilter(f map[string][]string) (*containerFilter, error) {
	out := &containerFilter{raw: f, ports: map[string]map[string]bool{}}
	for k, vals := range f {
		for _, v := range vals {
			switch k {
			case "label":
			case "name", "id":
				re, err := regexp.Compile(v)
				if err != nil {
					re = regexp.MustCompile(regexp.QuoteMeta(v))
				}
				if k == "name" {
					out.names = append(out.names, re)
				} else {
					out.ids = append(out.ids, re)
				}
			case "status":
				if !slices.Contains(containerStates, v) {
					return nil, invalidFilter(k, v)
				}
				out.all = true
			case "health":
				if !slices.Contains([]string{healthNone, healthStarting, healthHealthy, healthUnhealthy}, v) {
					return nil, invalidFilter(k, v)
				}
			case "exited":
				n, err := strconv.Atoi(v)
				if err != nil {
					return nil, invalidFilter(k, v)
				}
				out.exited = append(out.exited, n)
			case "before", "since":
				c, err := d.Lookup(v)
				if err != nil {
					return nil, err
				}
				if k == "before" {
					out.before = c.Created
				} else {
					out.since = c.Created
				}
			case "ancestor":
				im, err := d.Store.Lookup(v)
				if err == nil {
					out.ancestors = append(out.ancestors, im)
				}
			case "publish", "expose":
				if out.ports[k] == nil {
					out.ports[k] = map[string]bool{}
				}
				if err := addPorts(out.ports[k], v); err != nil {
					return nil, invalidFilter(k, v)
				}
			case "volume", "network", "isolation":
			case "is-task": // of a swarm service, which there are none of
				switch strings.ToLower(v) {
				case "1", "true":
					out.none = true
				case "0", "false":
				default:
					return nil, invalidFilter(k, v)
				}
			default:
				return nil, badRequest("invalid filter '" + k + "'")
			}
		}
	}
	return out, nil
}

// addPorts reads PORT[-PORT][/PROTO].
func addPorts(set map[string]bool, s string) error {
	ports, proto, _ := strings.Cut(s, "/")
	if proto == "" {
		proto = "tcp"
	}
	from, to, isRange := strings.Cut(ports, "-")
	a, err := strconv.ParseUint(from, 10, 16)
	b := a
	if err == nil && isRange {
		b, err = strconv.ParseUint(to, 10, 16)
	}
	if err != nil || b < a {
		return fmt.Errorf("invalid port %q", s)
	}
	for ; a <= b; a++ {
		set[portKey(int(a), proto)] = true
	}
	return nil
}

// match reports whether the container is to be shown.
func (f *containerFilter) match(c *Ctr) bool {
	if f.none {
		return false
	}
	c.mu.Lock()
	state, health, code := c.shownStateLocked(), c.healthStatusLocked(), c.exitCode
	c.mu.Unlock()
	if !f.before.IsZero() && !c.Created.Before(f.before) || !f.since.IsZero() && !c.Created.After(f.since) {
		return false
	}
	matches := func(res []*regexp.Regexp, names ...string) bool {
		return slices.ContainsFunc(res, func(re *regexp.Regexp) bool { return slices.ContainsFunc(names, re.MatchString) })
	}
	for k, vals := range f.raw {
		if len(vals) == 0 {
			continue
		}
		is := func(ok func(v string) bool) bool { return slices.ContainsFunc(vals, ok) }
		ok := true
		switch k {
		case "label":
			labels := merged(c.Image.Config.Config.Labels, c.Config.Labels)
			for _, l := range vals {
				ok = ok && hasLabel(labels, l)
			}
		case "name":
			ok = matches(f.names, c.name(), "/"+c.name())
		case "id":
			ok = matches(f.ids, c.ID)
		case "status":
			ok = slices.Contains(vals, state)
		case "health":
			ok = slices.Contains(vals, health)
		case "exited":
			ok = (state == "exited" || state == "dead") && slices.Contains(f.exited, code)
		case "ancestor":
			ok = slices.ContainsFunc(f.ancestors, func(im *image.Image) bool { return derivedFrom(c.Image, im) }) ||
				is(func(v string) bool { // an image that has lost its name, or is gone
					return v != "" && (v == c.Config.Image || strings.HasPrefix(strings.TrimPrefix(c.Image.ID, "sha256:"), strings.TrimPrefix(v, "sha256:")))
				})
		case "volume":
			ok = is(func(v string) bool {
				return slices.ContainsFunc(c.mounts, func(m mount) bool {
					return m.Volume == v || m.Volume == "" && m.Host == v || path.Clean(m.Guest) == path.Clean(v)
				})
			})
		case "network":
			ok = is(c.onNetwork)
		case "isolation":
			ok = is(func(v string) bool { return v == "" || v == "default" })
		case "publish":
			ok = false
			for p := range c.portBindings() {
				ok = ok || f.ports[k][withProto(p)]
			}
		case "expose":
			ok = false
			for p := range c.effective().ExposedPorts {
				ok = ok || f.ports[k][withProto(p)]
			}
			for p := range c.portBindings() {
				ok = ok || f.ports[k][withProto(p)]
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

func withProto(port string) string {
	if strings.Contains(port, "/") {
		return port
	}
	return port + "/tcp"
}

func (c *Ctr) name() string {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()
	return c.Name
}

// onNetwork reports whether the container is connected to the network with
// a name or ID.
func (c *Ctr) onNetwork(ref string) bool {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()
	for _, ep := range c.nets {
		n := c.d.networks[ep.networkID]
		if n != nil && (n.Name == ref || len(ref) > 0 && strings.HasPrefix(n.ID, ref)) {
			return true
		}
	}
	return false
}

// derivedFrom reports whether im is base or was built on it.
func derivedFrom(im, base *image.Image) bool {
	if im.ID == base.ID {
		return true
	}
	l, b := im.Config.RootFS.DiffIDs, base.Config.RootFS.DiffIDs
	return len(b) > 0 && len(l) >= len(b) && slices.Equal(l[:len(b)], b)
}

// imageFilter decides which images docker images shows.
func (d *Daemon) imageFilter(f map[string][]string) (func(*image.Image) bool, error) {
	var before, since, until time.Time
	for k, vals := range f {
		for _, v := range vals {
			switch k {
			case "dangling":
				if v != "true" && v != "false" && v != "1" && v != "0" {
					return nil, invalidFilter(k, v)
				}
			case "label", "reference":
			case "before", "since":
				im, err := d.Store.Lookup(v)
				if err != nil {
					return nil, notFound("No such image: " + v)
				}
				if k == "before" {
					before = imageCreated(im)
				} else {
					since = imageCreated(im)
				}
			case "until":
				t, err := parseUntil(v, time.Now())
				if err != nil {
					return nil, invalidFilter(k, v)
				}
				until = t
			default:
				return nil, badRequest("invalid filter '" + k + "'")
			}
		}
	}
	return func(im *image.Image) bool {
		created := imageCreated(im)
		for _, l := range f["label"] {
			if !hasLabel(im.Config.Config.Labels, l) {
				return false
			}
		}
		switch {
		case len(f["dangling"]) > 0 && isTrue(f["dangling"][0]) != (len(im.Names) == 0),
			len(f["reference"]) > 0 && !matchesReference(im, f["reference"]),
			!before.IsZero() && !created.Before(before),
			!since.IsZero() && !created.After(since),
			!until.IsZero() && !created.Before(until):
			return false
		}
		return true
	}, nil
}
