package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/shibukawa/bacon/internal/container"
)

// volume is a named volume. It is stored in volumes/<name>/volume.json next
// to the data directory _data, so it outlives the daemon.
type volume struct {
	Name       string
	CreatedAt  time.Time
	Labels     map[string]string
	DriverOpts map[string]string `json:",omitempty"`
}

var volumeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// checkVolumeName rejects names that are not a single directory name of their
// own on Windows ("..", "NUL", "a." which is the same as "a").
func checkVolumeName(name string) error {
	if !volumeName.MatchString(name) || !filepath.IsLocal(name) || strings.HasSuffix(name, ".") {
		return badRequest(fmt.Sprintf("%q is not a valid volume name: use [a-zA-Z0-9][a-zA-Z0-9_.-]", name))
	}
	return nil
}

func (d *Daemon) volumeDir(name string) string {
	return filepath.Join(d.Store.Root, "volumes", name)
}

func (v *volume) path(d *Daemon) string { return filepath.Join(d.volumeDir(v.Name), "_data") }

// volume loads a volume.
func (d *Daemon) volume(name string) (*volume, error) {
	missing := notFound("get " + name + ": no such volume")
	if checkVolumeName(name) != nil {
		return nil, missing
	}
	fi, err := os.Stat(d.volumeDir(name))
	if err != nil || !fi.IsDir() {
		return nil, missing
	}
	v := &volume{CreatedAt: fi.ModTime()} // volumes of older versions have no file
	b, err := os.ReadFile(filepath.Join(d.volumeDir(name), "volume.json"))
	if err == nil {
		err = json.Unmarshal(b, v)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("volume %s: %w", name, err)
	}
	if v.Name != "" && v.Name != name { // the same directory on Windows
		return nil, conflict(fmt.Sprintf("volume %s: the name differs only in case from the existing volume %s", name, v.Name))
	}
	v.Name = name
	return v, nil
}

func isNotFound(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.code == 404
}

// ensureVolumeLocked returns the volume of the given name, creating it if
// needed; an existing one keeps its labels. The caller holds d.volMu.
func (d *Daemon) ensureVolumeLocked(name string, labels, opts map[string]string) (*volume, error) {
	if name == "" {
		name = container.NewID()
	}
	if err := checkVolumeName(name); err != nil {
		return nil, err
	}
	v, err := d.volume(name)
	if err == nil {
		return v, os.MkdirAll(v.path(d), 0o755)
	} else if !isNotFound(err) {
		return nil, err
	}
	v = &volume{Name: name, CreatedAt: time.Now(), Labels: labels, DriverOpts: opts}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(v.path(d), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(d.volumeDir(name), "volume.json"), b, 0o644); err != nil {
		os.RemoveAll(d.volumeDir(name))
		return nil, err
	}
	d.event("volume", "create", name, map[string]string{"driver": "local"})
	return v, nil
}

// volumeUser returns a container that uses the volume, or nil.
func (d *Daemon) volumeUser(name string) *Ctr {
	for _, c := range d.list() {
		for _, m := range c.mounts {
			if m.Volume == name {
				return c
			}
		}
	}
	return nil
}

func (d *Daemon) removeVolume(name string) error {
	d.volMu.Lock()
	defer d.volMu.Unlock()
	if _, err := d.volume(name); err != nil {
		return err
	}
	if c := d.volumeUser(name); c != nil {
		return conflict(fmt.Sprintf("remove %s: volume is in use - [%s]", name, c.ID))
	}
	if err := os.RemoveAll(d.volumeDir(name)); err != nil {
		return err
	}
	d.event("volume", "destroy", name, map[string]string{"driver": "local"})
	return nil
}

// mount is a bind mount or volume of a container.
type mount struct {
	container.Bind
	Volume string // volume name, or "" for a bind mount
	NoCopy bool   `json:",omitempty"` // a new volume stays empty
	fresh  bool   // an anonymous volume made for this container
	Socket bool   `json:",omitempty"` // the Docker socket; see guest.go
}

// resolveMountsLocked turns the mounts of a create request into host
// directories, creating missing volumes. Each path of volumes (VOLUME of the
// image, docker run -v /path) that no mount covers gets an anonymous volume,
// as in Docker. Volumes are filled from the image when the container mounts
// them empty, unless nocopy. The caller holds d.volMu until the container
// is registered, so that the volumes cannot be removed meanwhile.
func (d *Daemon) resolveMountsLocked(host HostConfig, volumes map[string]struct{}) ([]mount, error) {
	var out []mount
	var labels []map[string]string // of out
	for _, ref := range host.VolumesFrom {
		ref, mode, _ := strings.Cut(ref, ":")
		if mode != "" && mode != "ro" && mode != "rw" && mode != "z" && mode != "Z" {
			return nil, badRequest("invalid mode for volumes-from: " + mode)
		}
		o, err := d.Lookup(ref)
		if err != nil {
			return nil, err
		}
		for _, m := range o.mounts {
			m.ReadOnly = m.ReadOnly || mode == "ro"
			m.NoCopy = true
			out, labels = append(out, m), append(labels, nil)
		}
	}
	inherited := len(out)
	for _, s := range host.Binds {
		b, err := parseBind(s)
		if err != nil {
			return nil, badRequest(err.Error())
		}
		m := mount{Bind: b}
		// "name:/path" is a volume; host paths have a separator or drive.
		if !strings.ContainsAny(b.Host, `/\:`) {
			m.Volume, m.NoCopy = b.Host, hasBindOption(s, "nocopy")
		} else {
			m.Socket = d.isDockerSocket(b.Host)
		}
		out, labels = append(out, m), append(labels, nil)
	}
	for _, hm := range host.Mounts {
		m := mount{Bind: container.Bind{Host: hm.Source, Guest: hm.Target, ReadOnly: hm.ReadOnly}}
		var l map[string]string
		switch hm.Type {
		case "bind", "":
			m.Socket = d.isDockerSocket(hm.Source)
		case "volume":
			m.Volume = hm.Source
			if hm.VolumeOptions != nil {
				l, m.NoCopy = hm.VolumeOptions.Labels, hm.VolumeOptions.NoCopy
			}
			if m.Volume == "" {
				m.Volume, m.fresh = container.NewID(), true
				l = merged(l, map[string]string{anonymousLabel: ""})
			}
		default: // tmpfs, see applyResources
			continue
		}
		out, labels = append(out, m), append(labels, l)
	}
	// What the container mounts itself comes before what it inherits.
	for i := 0; i < inherited; i++ {
		if slices.ContainsFunc(out[i+1:], func(m mount) bool { return samePath(m.Guest, out[i].Guest) }) {
			out, labels = slices.Delete(out, i, i+1), slices.Delete(labels, i, i+1)
			i, inherited = i-1, inherited-1
		}
	}
	for i, m := range out {
		if slices.ContainsFunc(out[i+1:], func(o mount) bool { return samePath(m.Guest, o.Guest) }) {
			return nil, badRequest("Duplicate mount point: " + m.Guest)
		}
	}
	for _, m := range out { // before creating any
		if m.Volume != "" {
			if err := checkVolumeName(m.Volume); err != nil {
				return nil, err
			}
		}
	}
	for i, m := range out {
		if m.Volume != "" {
			v, err := d.ensureVolumeLocked(m.Volume, labels[i], nil)
			if err != nil {
				return nil, err
			}
			out[i].Host = v.path(d)
		}
	}
	anon, err := d.anonymousMountsLocked(volumes, host, out)
	return append(out, anon...), err
}

func samePath(a, b string) bool { return path.Clean("/"+a) == path.Clean("/"+b) }

// anonymousMountsLocked returns new volumes for the directories that the
// image (VOLUME) or the request (-v /path) declares as volumes, unless
// something else is mounted there. The caller holds d.volMu.
func (d *Daemon) anonymousMountsLocked(declared map[string]struct{}, host HostConfig, mounts []mount) ([]mount, error) {
	var out []mount
next:
	for _, p := range slices.Sorted(maps.Keys(declared)) {
		if path.Clean("/"+p) == "/" {
			return nil, badRequest("invalid volume specification: '" + p + "': destination can't be '/'")
		}
		for _, m := range mounts {
			if samePath(m.Guest, p) {
				continue next
			}
		}
		for _, m := range out {
			if samePath(m.Guest, p) {
				continue next
			}
		}
		for t := range host.Tmpfs {
			if samePath(t, p) {
				continue next
			}
		}
		for _, m := range host.Mounts {
			if samePath(m.Target, p) {
				continue next
			}
		}
		v, err := d.ensureVolumeLocked("", map[string]string{anonymousLabel: ""}, nil)
		if err != nil {
			return out, err
		}
		out = append(out, mount{Bind: container.Bind{Host: v.path(d), Guest: path.Clean("/" + p)}, Volume: v.Name, fresh: true})
	}
	return out, nil
}

// RemoveWithVolumes is Remove, which also deletes the anonymous volumes of
// the container that no other uses (docker rm -v).
func (d *Daemon) RemoveWithVolumes(c *Ctr, force bool) error {
	if err := d.Remove(c, force); err != nil {
		return err
	}
	for _, m := range c.mounts {
		if m.Volume == "" {
			continue
		}
		v, err := d.volume(m.Volume)
		if err != nil {
			continue
		}
		if _, ok := v.Labels[anonymousLabel]; !ok {
			continue
		}
		if err := d.removeVolume(m.Volume); err != nil && !isNotFound(err) {
			var ae *apiError
			if !errors.As(err, &ae) { // not in use by others, but stuck
				fmt.Fprintf(os.Stderr, "bacon: volume %s of a removed container is left: %v\n", m.Volume, err)
			}
		}
	}
	return nil
}

// mountsInfo is the Mounts field of docker ps and inspect.
func (c *Ctr) mountsInfo() []map[string]any {
	out := []map[string]any{}
	for _, m := range c.mounts {
		mode := "rw"
		if m.ReadOnly {
			mode = "ro"
		}
		info := map[string]any{
			"Type": "bind", "Source": m.Host, "Destination": m.Guest, "Mode": mode, "RW": !m.ReadOnly, "Propagation": "",
		}
		if m.Volume != "" {
			info["Type"], info["Name"], info["Driver"] = "volume", m.Volume, "local"
		}
		out = append(out, info)
	}
	return out
}

// ---- HTTP ----

func notNil(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

func (v *volume) info(d *Daemon) map[string]any {
	return map[string]any{
		"Name": v.Name, "Driver": "local", "Mountpoint": v.path(d), "Scope": "local",
		"Labels": notNil(v.Labels), "Options": notNil(v.DriverOpts), "CreatedAt": v.CreatedAt.Format(time.RFC3339),
	}
}

func (s *Server) volumesList(w http.ResponseWriter, r *http.Request) {
	filters, err := parseFilters(r.URL.Query().Get("filters"))
	if err != nil {
		writeErr(w, badRequest("invalid filters: "+err.Error()))
		return
	}
	for k := range filters {
		if !slices.Contains([]string{"name", "driver", "dangling", "label"}, k) {
			writeErr(w, badRequest("invalid filter '"+k+"'"))
			return
		}
	}
	vols := []map[string]any{}
	for _, v := range s.D.volumes() {
		ok, err := matchResource(filters, v.Labels, func(k, val string) (bool, bool) {
			switch k {
			case "name":
				return strings.Contains(v.Name, val), true
			case "driver":
				return val == "local", true
			case "dangling":
				return isTrue(val) == (s.D.volumeUser(v.Name) == nil), true
			}
			return false, false
		})
		if err != nil {
			writeErr(w, err)
			return
		}
		if ok {
			vols = append(vols, v.info(s.D))
		}
	}
	writeJSON(w, 200, map[string]any{"Volumes": vols, "Warnings": []string{}})
}

func (s *Server) volumeCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name       string
		Labels     map[string]string
		DriverOpts map[string]string
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
		writeErr(w, badRequest(err.Error()))
		return
	}
	s.D.volMu.Lock()
	v, err := s.D.ensureVolumeLocked(req.Name, req.Labels, req.DriverOpts)
	s.D.volMu.Unlock()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 201, v.info(s.D))
}

func (s *Server) volumeInspect(w http.ResponseWriter, r *http.Request) {
	v, err := s.D.volume(r.PathValue("name"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, v.info(s.D))
}

func (s *Server) volumeDelete(w http.ResponseWriter, r *http.Request) {
	err := s.D.removeVolume(r.PathValue("name"))
	if err != nil && !(qbool(r, "force") && isNotFound(err)) {
		writeErr(w, err)
		return
	}
	w.WriteHeader(204)
}
