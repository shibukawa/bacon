package api

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shibukawa/bacon/internal/image"
)

// eventLimit is how many past events docker events --since can show. Docker
// keeps 256.
const eventLimit = 1000

type broadcaster struct {
	mu   sync.Mutex
	subs map[chan map[string]any]struct{}
	past []map[string]any
}

func newBroadcaster() *broadcaster { return &broadcaster{subs: map[chan map[string]any]struct{}{}} }

func (b *broadcaster) emit(ev map[string]any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.past) >= eventLimit {
		b.past = slices.Delete(b.past, 0, len(b.past)-eventLimit+1)
	}
	b.past = append(b.past, ev)
	for ch := range b.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

// subscribe returns the past events and a channel with those that follow.
func (b *broadcaster) subscribe() ([]map[string]any, chan map[string]any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ch := make(chan map[string]any, 64)
	b.subs[ch] = struct{}{}
	return slices.Clone(b.past), ch
}

func (b *broadcaster) unsubscribe(ch chan map[string]any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.subs, ch)
}

func (d *Daemon) event(typ, action, id string, attrs map[string]string) {
	now := time.Now()
	ev := map[string]any{
		"Type": typ, "Action": action, "status": action, "id": id,
		"Actor": map[string]any{"ID": id, "Attributes": notNil(attrs)},
		"scope": "local", "time": now.Unix(), "timeNano": now.UnixNano(),
	}
	if typ == "container" {
		ev["from"] = attrs["image"]
	}
	d.events.emit(ev)
}

// event reports something about the container. Like Docker it adds the labels,
// which clients use to find their containers.
func (c *Ctr) event(action string, attrs map[string]string) {
	all := merged(c.Image.Config.Config.Labels, c.Config.Labels)
	all["image"], all["name"] = c.Config.Image, c.Name
	maps.Copy(all, attrs)
	c.d.event("container", action, c.ID, all)
}

// eventFilters are the filters of docker events, and the type of object for
// those that name one.
var eventFilters = map[string]string{
	"event": "", "type": "", "label": "", "scope": "",
	"container": "container", "image": "image", "network": "network", "volume": "volume",
	// Types that have no events here.
	"config": "config", "daemon": "daemon", "node": "node", "plugin": "plugin", "secret": "secret", "service": "service",
}

func checkEventFilters(f map[string][]string) error {
	for k := range f {
		if _, ok := eventFilters[k]; !ok {
			return badRequest(fmt.Sprintf("invalid filter '%s'", k))
		}
	}
	return nil
}

// matchEvent applies the filters of docker events: all labels must match, and
// one of the values of each other filter.
func matchEvent(ev map[string]any, f map[string][]string) bool {
	actor := ev["Actor"].(map[string]any)
	typ, action, id := ev["Type"].(string), ev["Action"].(string), actor["ID"].(string)
	attrs := actor["Attributes"].(map[string]string)
	for k, vals := range f {
		match := func(v string) bool {
			switch k {
			case "label":
				return hasLabel(attrs, v)
			case "event":
				// "health_status" stands for "health_status: healthy".
				return v == action || strings.HasPrefix(action, v+":")
			case "type":
				return v == typ
			case "scope":
				return v == ev["scope"]
			case "image":
				// Also finds the events of its containers.
				name := attrs["name"]
				if typ == "container" {
					name = attrs["image"]
				} else if typ != "image" {
					return false
				}
				return v == id || v == name || v == strings.TrimSuffix(name, ":latest")
			}
			return typ == eventFilters[k] && (strings.HasPrefix(id, v) || attrs["name"] == strings.TrimPrefix(v, "/"))
		}
		if k == "label" {
			if slices.ContainsFunc(vals, func(v string) bool { return !match(v) }) {
				return false
			}
		} else if len(vals) > 0 && !slices.ContainsFunc(vals, match) {
			return false
		}
	}
	return true
}

// parseTime reads the time formats of the Engine API, seconds since 1970 with
// an optional fraction. The docker CLI converts others, such as 10m, to it.
func parseTime(s string) (time.Time, error) {
	sec, frac, _ := strings.Cut(s, ".")
	n, err := strconv.ParseInt(sec, 10, 64)
	if err != nil {
		return time.Time{}, err
	}
	if frac == "" {
		return time.Unix(n, 0), nil
	}
	ns, err := strconv.ParseUint((frac + "00000000")[:max(9, len(frac))], 10, 64)
	if err != nil || len(frac) > 9 {
		return time.Time{}, fmt.Errorf("bad fraction %q", frac)
	}
	return time.Unix(n, int64(ns)), nil
}

// timeRange returns the since and until parameters; zero means no limit.
func timeRange(r *http.Request) (since, until time.Time, err error) {
	for k, t := range map[string]*time.Time{"since": &since, "until": &until} {
		v := r.URL.Query().Get(k)
		if v == "" || v == "0" {
			continue
		}
		if *t, err = parseTime(v); err != nil {
			return since, until, badRequest(fmt.Sprintf("invalid value for %q: %q is not a Unix timestamp in seconds", k, v))
		}
	}
	if !since.IsZero() && !until.IsZero() && until.Before(since) {
		return since, until, badRequest("`since` time cannot be after `until` time")
	}
	return since, until, nil
}

func (s *Server) eventsH(w http.ResponseWriter, r *http.Request) {
	since, until, err := timeRange(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	filters, err := parseFilters(r.URL.Query().Get("filters"))
	if err != nil {
		writeErr(w, badRequest("invalid filters: "+err.Error()))
		return
	}
	if err := checkEventFilters(filters); err != nil {
		writeErr(w, err)
		return
	}
	past, ch := s.D.events.subscribe()
	defer s.D.events.unsubscribe(ch)
	var end <-chan time.Time // never, without until
	if !until.IsZero() {
		t := time.NewTimer(time.Until(until))
		defer t.Stop()
		end = t.C
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fl, _ := w.(http.Flusher)
	flush := func() {
		if fl != nil {
			fl.Flush()
		}
	}
	enc := json.NewEncoder(w)
	send := func(ev map[string]any) {
		at := time.Unix(0, ev["timeNano"].(int64))
		if !since.IsZero() && at.Before(since) || !until.IsZero() && at.After(until) || !matchEvent(ev, filters) {
			return
		}
		enc.Encode(ev)
	}
	if !since.IsZero() || !until.IsZero() {
		for _, ev := range past {
			send(ev)
		}
	}
	flush()
	for {
		select {
		case ev := <-ch:
			send(ev)
			flush()
		case <-end:
			for { // what came just before the end
				select {
				case ev := <-ch:
					send(ev)
				default:
					return
				}
			}
		case <-r.Context().Done():
			return
		}
	}
}

// Reloaded tells the event stream that the settings of registries were read
// again (SIGHUP), as with the "daemon reload" event of dockerd.
func (d *Daemon) Reloaded() {
	r := image.RegistrySettings()
	d.event("daemon", "reload", "bacon", map[string]string{
		"insecure-registries": "[" + strings.Join(r.Insecure, " ") + "]",
		"registry-mirrors":    "[" + strings.Join(r.Mirrors, " ") + "]",
	})
}
