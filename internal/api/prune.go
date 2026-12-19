package api

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"time"
)

// anonymousLabel marks the volumes that a container asked for without a name,
// as Docker does; docker volume prune removes only these unless asked for all.
const anonymousLabel = "com.docker.volume.anonymous"

// pruneFilter is the filters of the prune endpoints.
type pruneFilter struct {
	labels, notLabels []string
	until             time.Time // zero for none
	all               bool
	dangling          *bool // nil for none
}

// parsePruneFilter reads the filters of a prune request; known are label,
// label! and the extra ones named.
func parsePruneFilter(r *http.Request, extra ...string) (pruneFilter, error) {
	var f pruneFilter
	filters, err := parseFilters(r.URL.Query().Get("filters"))
	if err != nil {
		return f, badRequest("invalid filters: " + err.Error())
	}
	for k, vals := range filters {
		switch {
		case k == "label":
			f.labels = vals
		case k == "label!":
			f.notLabels = vals
		case k == "until" && slices.Contains(extra, k):
			if len(vals) != 1 {
				return f, badRequest("invalid filter 'until': give one value")
			}
			if f.until, err = parseUntil(vals[0], time.Now()); err != nil {
				return f, badRequest("invalid filter 'until=" + vals[0] + "': " + err.Error())
			}
		case k == "all" && slices.Contains(extra, k):
			for _, v := range vals {
				f.all = f.all || isTrue(v)
			}
		case k == "dangling" && slices.Contains(extra, k):
			for _, v := range vals {
				switch v {
				case "true", "1":
					f.dangling = new(true)
				case "false", "0":
					f.dangling = new(false)
				default:
					return f, badRequest("invalid filter 'dangling=" + v + "'")
				}
			}
		default:
			return f, badRequest("invalid filter '" + k + "'")
		}
	}
	return f, nil
}

// match reports whether a resource with the labels, created at the time, is
// to be pruned by the filter.
func (f pruneFilter) match(labels map[string]string, created time.Time) bool {
	for _, l := range f.labels {
		if !hasLabel(labels, l) {
			return false
		}
	}
	for _, l := range f.notLabels {
		if hasLabel(labels, l) {
			return false
		}
	}
	return f.until.IsZero() || created.Before(f.until)
}

// parseUntil reads the until filter of prune: a duration back from now (10m,
// 24h), seconds since 1970, or a date in RFC 3339 or a shorter form of it.
func parseUntil(s string, now time.Time) (time.Time, error) {
	if d, err := time.ParseDuration(s); err == nil {
		return now.Add(-d), nil
	}
	if t, err := parseTime(s); err == nil {
		return t, nil
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, badRequest("not a duration, a Unix timestamp or a date")
}

// dirSize returns the bytes of the files under a directory.
func dirSize(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			if fi, err := e.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// volumes returns all volumes, by name.
func (d *Daemon) volumes() []*volume {
	var out []*volume
	ents, _ := os.ReadDir(filepath.Join(d.Store.Root, "volumes"))
	for _, e := range ents {
		if v, err := d.volume(e.Name()); err == nil {
			out = append(out, v)
		}
	}
	return out
}

// pruneVolumes removes the volumes that no container uses: the anonymous
// ones only, unless f.all.
func (d *Daemon) pruneVolumes(f pruneFilter) (deleted []string, freed int64) {
	d.volMu.Lock()
	defer d.volMu.Unlock()
	for _, v := range d.volumes() {
		if _, anon := v.Labels[anonymousLabel]; !anon && !f.all || !f.match(v.Labels, v.CreatedAt) || d.volumeUser(v.Name) != nil {
			continue
		}
		size := dirSize(v.path(d))
		if err := os.RemoveAll(d.volumeDir(v.Name)); err != nil {
			continue
		}
		d.event("volume", "destroy", v.Name, map[string]string{"driver": "local"})
		deleted, freed = append(deleted, v.Name), freed+size
	}
	return deleted, freed
}

// pruneNetworks removes the networks that were created and have no running
// containers.
func (d *Daemon) pruneNetworks(f pruneFilter) []string {
	d.mu.Lock()
	var candidates []*network
	for _, n := range d.networks {
		if !n.builtin && f.match(n.Labels, n.Created) && len(d.connectedLocked(n)) == 0 {
			candidates = append(candidates, n)
		}
	}
	d.mu.Unlock()
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Name < candidates[j].Name })
	var deleted []string
	for _, n := range candidates {
		// removeNetwork checks again: a container may have started since.
		if d.removeNetwork(n.ID) == nil {
			deleted = append(deleted, n.Name)
		}
	}
	return deleted
}

// ---- HTTP ----

func (s *Server) volumesPrune(w http.ResponseWriter, r *http.Request) {
	f, err := parsePruneFilter(r, "all")
	if err != nil {
		writeErr(w, err)
		return
	}
	deleted, freed := s.D.pruneVolumes(f)
	if deleted == nil {
		deleted = []string{}
	}
	s.D.event("volume", "prune", "", map[string]string{"reclaimed": strconv.FormatInt(freed, 10)})
	writeJSON(w, 200, map[string]any{"VolumesDeleted": deleted, "SpaceReclaimed": freed})
}

func (s *Server) networksPrune(w http.ResponseWriter, r *http.Request) {
	f, err := parsePruneFilter(r, "until")
	if err != nil {
		writeErr(w, err)
		return
	}
	deleted := s.D.pruneNetworks(f)
	if deleted == nil {
		deleted = []string{}
	}
	s.D.event("network", "prune", "", nil)
	writeJSON(w, 200, map[string]any{"NetworksDeleted": deleted})
}
