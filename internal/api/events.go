//go:build windows

package api

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

type broadcaster struct {
	mu   sync.Mutex
	subs map[chan map[string]any]struct{}
}

func newBroadcaster() *broadcaster { return &broadcaster{subs: map[chan map[string]any]struct{}{}} }

func (b *broadcaster) emit(ev map[string]any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.subs {
		select {
		case ch <- ev:
		default:
		}
	}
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

func (s *Server) eventsH(w http.ResponseWriter, r *http.Request) {
	filters, err := parseFilters(r.URL.Query().Get("filters"))
	if err != nil {
		writeErr(w, badRequest("invalid filters: "+err.Error()))
		return
	}
	if err := checkEventFilters(filters); err != nil {
		writeErr(w, err)
		return
	}
	ch := make(chan map[string]any, 64)
	s.D.events.mu.Lock()
	s.D.events.subs[ch] = struct{}{}
	s.D.events.mu.Unlock()
	defer func() {
		s.D.events.mu.Lock()
		delete(s.D.events.subs, ch)
		s.D.events.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fl, _ := w.(http.Flusher)
	if fl != nil {
		fl.Flush()
	}
	enc := json.NewEncoder(w)
	for {
		select {
		case ev := <-ch:
			if !matchEvent(ev, filters) {
				continue
			}
			enc.Encode(ev)
			if fl != nil {
				fl.Flush()
			}
		case <-r.Context().Done():
			return
		}
	}
}
