//go:build windows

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
)

// eventLimit is how many past events docker events --since can show. Docker
// keeps 256.
const eventLimit = 1000

type event struct {
	Type   string
	Action string
	Actor  eventActor

	// For clients of older API versions.
	Status string `json:"status"`
	ID     string `json:"id"`

	Scope    string `json:"scope"`
	Time     int64  `json:"time"`
	TimeNano int64  `json:"timeNano"`
}

type eventActor struct {
	ID         string
	Attributes map[string]string
}

type broadcaster struct {
	mu   sync.Mutex
	subs map[chan event]struct{}
	past []event
}

func newBroadcaster() *broadcaster { return &broadcaster{subs: map[chan event]struct{}{}} }

func (b *broadcaster) emit(ev event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	ev.Time, ev.TimeNano = now.Unix(), now.UnixNano()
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
func (b *broadcaster) subscribe() ([]event, chan event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ch := make(chan event, 64)
	b.subs[ch] = struct{}{}
	return slices.Clone(b.past), ch
}

func (b *broadcaster) unsubscribe(ch chan event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.subs, ch)
}

func (d *Daemon) event(typ, action, id string, attrs map[string]string) {
	if attrs == nil {
		attrs = map[string]string{}
	}
	d.events.emit(event{Type: typ, Action: action, Actor: eventActor{id, attrs}, Status: action, ID: id, Scope: "local"})
}

// event reports an event of the container. Like in Docker, the attributes
// include its labels: docker compose selects events by them.
func (c *Ctr) event(action string, attrs map[string]string) {
	all := map[string]string{}
	maps.Copy(all, c.Config.Labels)
	all["name"], all["image"] = c.Name, c.Config.Image
	maps.Copy(all, attrs)
	c.d.event("container", action, c.ID, all)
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

var eventFilters = []string{"config", "container", "daemon", "event", "image", "label", "network", "node", "plugin", "scope", "secret", "service", "type", "volume"}

// match reports whether the event passes the filters of docker events. One
// value of each filter must match, but all labels.
func (ev event) match(filters map[string][]string) bool {
	attrs := ev.Actor.Attributes
	for k, vals := range filters {
		if len(vals) == 0 {
			continue
		}
		one := func(v string) bool {
			switch k {
			case "type":
				return ev.Type == v
			case "scope":
				return ev.Scope == v
			case "event": // health_status also selects "health_status: healthy"
				return ev.Action == v || strings.HasPrefix(ev.Action, v+":")
			case "label":
				return hasLabel(attrs, v)
			case "image":
				name := attrs["image"]
				if ev.Type == "image" {
					name = attrs["name"]
				}
				return v == ev.Actor.ID || name != "" && (v == name || v == withoutTag(name))
			default: // the kind of object; Docker accepts the start of the ID or name
				return ev.Type == k && (strings.HasPrefix(ev.Actor.ID, v) || strings.HasPrefix(attrs["name"], v))
			}
		}
		if k == "label" {
			if slices.ContainsFunc(vals, func(v string) bool { return !one(v) }) {
				return false
			}
		} else if !slices.ContainsFunc(vals, one) {
			return false
		}
	}
	return true
}

// withoutTag removes the tag, but not the port of a registry.
func withoutTag(name string) string {
	if i := strings.LastIndexByte(name, ':'); i > strings.LastIndexByte(name, '/') {
		return name[:i]
	}
	return name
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
	for k := range filters {
		if !slices.Contains(eventFilters, k) {
			writeErr(w, badRequest(fmt.Sprintf("invalid filter '%s'", k)))
			return
		}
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
	send := func(ev event) {
		at := time.Unix(0, ev.TimeNano)
		if !since.IsZero() && at.Before(since) || !until.IsZero() && at.After(until) || !ev.match(filters) {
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
