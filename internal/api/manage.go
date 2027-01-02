package api

import (
	"fmt"
	"sort"
	"time"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/image"
)

// What the built-in monitor (package monitor) lists and changes besides
// starting and stopping containers. The handlers of the Engine API use the
// same functions, so both do the same.

// StopTimeout is how long the container gets to end after the stop signal:
// 10 s as in Docker, and 30 s for Android, whose init shuts it down at the
// signal (a "shutdown,container": services stopped, vold's volumes
// unmounted). That takes it a second or two, but up to its own timeouts
// (6 s for services to stop, and more for vold) when some are slow; killed,
// it loses what it has not written yet.
func (c *Ctr) StopTimeout() time.Duration {
	if c.Config.StopTimeout != nil {
		return time.Duration(*c.Config.StopTimeout) * time.Second
	}
	if c.Image != nil && container.IsAndroid(c.Image.Config.Config.Labels, c.Image.Config.Config.Env) {
		return 30 * time.Second
	}
	return 10 * time.Second
}

// Restart stops the container, if it runs, and starts it.
func (c *Ctr) Restart(timeout time.Duration) error {
	c.Stop(timeout, 0)
	return c.Start()
}

// ImageInfo describes an image in the list of the monitor.
type ImageInfo struct {
	ID         string
	Names      []string // short, like nginx:alpine; none for an image without a name
	Size       int64
	Created    time.Time
	Containers []string // names of the containers made from it
}

func imageCreated(im *image.Image) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, im.Config.Created); err == nil {
		return t
	}
	return im.Created
}

// Images lists the images that users see, the newest first.
func (d *Daemon) Images() ([]ImageInfo, error) {
	ims, err := d.Store.Visible()
	if err != nil {
		return nil, err
	}
	users := map[string][]string{}
	for _, c := range d.list() {
		users[c.Image.ID] = append(users[c.Image.ID], c.Name)
	}
	out := []ImageInfo{}
	for _, im := range ims {
		i := ImageInfo{ID: im.ID, Names: []string{}, Size: im.Size, Created: imageCreated(im), Containers: append([]string{}, users[im.ID]...)}
		for _, n := range im.Names {
			i.Names = append(i.Names, image.ShortName(n))
		}
		sort.Strings(i.Containers)
		out = append(out, i)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, nil
}

// RemoveImage removes the name ref from its image, or the image itself if
// ref is its ID or its only name. An image that containers were made from
// needs force. It returns what happened in the words of the Engine API.
func (d *Daemon) RemoveImage(ref string, force bool) ([]map[string]string, error) {
	im, err := d.Store.Lookup(ref)
	if err != nil {
		return nil, notFound("No such image: " + ref)
	}
	for _, c := range d.list() {
		if c.Image.ID == im.ID && !force {
			return nil, conflict(fmt.Sprintf("conflict: unable to remove repository reference %q (must force) - container %s is using its referenced image %s", ref, c.ID[:12], image.ShortID(im.ID)))
		}
	}
	norm := image.NormalizeName(ref)
	var out []map[string]string
	var keep []string
	for _, n := range im.Names {
		if n == norm {
			out = append(out, map[string]string{"Untagged": image.ShortName(n)})
		} else {
			keep = append(keep, n)
		}
	}
	if len(out) > 0 && len(keep) > 0 {
		im.Names = keep
		d.Store.SetNames(im)
	} else {
		d.Store.Remove(im.ID)
		out = append(out, map[string]string{"Deleted": im.ID})
	}
	return out, nil
}

// PruneImages removes the images without a name that no container was made
// from, with all also the named ones, and then the layers that no image
// needs. It returns what was removed and the bytes that this freed.
func (d *Daemon) PruneImages(all bool) ([]map[string]string, int64, error) {
	return d.pruneImages(pruneFilter{all: all})
}

func (d *Daemon) pruneImages(f pruneFilter) ([]map[string]string, int64, error) {
	inUse := map[string]bool{}
	for _, c := range d.list() {
		inUse[c.Image.ID] = true
	}
	ims, err := d.Store.Images()
	if err != nil {
		return nil, 0, err
	}
	deleted := []map[string]string{}
	for _, im := range ims {
		if inUse[im.ID] || len(im.Names) > 0 && !f.all || !f.match(im.Config.Config.Labels, imageCreated(im)) {
			continue
		}
		if d.Store.Remove(im.ID) == nil {
			for _, n := range im.Names {
				deleted = append(deleted, map[string]string{"Untagged": image.ShortName(n)})
			}
			deleted = append(deleted, map[string]string{"Deleted": im.ID})
			d.event("image", "delete", im.ID, nil)
		}
	}
	// Containers keep their image record even if it was removed (rmi -f).
	var keep []*image.Image
	for _, c := range d.list() {
		keep = append(keep, c.Image)
	}
	return deleted, d.Store.RemoveUnusedLayers(keep), nil
}

// VolumeInfo describes a volume in the list of the monitor.
type VolumeInfo struct {
	Name       string
	Project    string // of docker compose
	Created    time.Time
	Containers []string // names of the containers that mount it
}

// Volumes lists the volumes by name.
func (d *Daemon) Volumes() []VolumeInfo {
	users := map[string][]string{}
	for _, c := range d.list() {
		for _, m := range c.mounts {
			if m.Volume != "" {
				users[m.Volume] = append(users[m.Volume], c.Name)
			}
		}
	}
	out := []VolumeInfo{}
	for _, v := range d.volumes() {
		i := VolumeInfo{Name: v.Name, Project: v.Labels["com.docker.compose.project"], Created: v.CreatedAt, Containers: append([]string{}, users[v.Name]...)}
		sort.Strings(i.Containers)
		out = append(out, i)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// RemoveVolume deletes a volume and its files. A volume that a container
// mounts stays.
func (d *Daemon) RemoveVolume(name string) error { return d.removeVolume(name) }

// NetworkInfo describes a network in the list of the monitor.
type NetworkInfo struct {
	ID, Name, Driver string
	Project          string // of docker compose
	Subnet           string `json:",omitempty"`
	Builtin          bool   // bridge, host and none, which cannot be removed
	Created          time.Time
	Containers       []string // names of the containers on it, running or not
}

// Networks lists the networks by name, the pre-defined ones last.
func (d *Daemon) Networks() []NetworkInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := []NetworkInfo{}
	for _, n := range d.networks {
		i := NetworkInfo{ID: n.ID, Name: n.Name, Driver: n.Driver, Project: n.Labels["com.docker.compose.project"], Builtin: n.builtin, Created: n.Created, Containers: []string{}}
		if n.connects() {
			i.Subnet = n.subnet().String()
		}
		for _, c := range d.containers {
			for _, ep := range c.nets {
				if ep.networkID == n.ID {
					i.Containers = append(i.Containers, c.Name)
					break
				}
			}
		}
		sort.Strings(i.Containers)
		out = append(out, i)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Builtin != out[j].Builtin {
			return out[j].Builtin
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// RemoveNetwork deletes a network that no running container is on.
func (d *Daemon) RemoveNetwork(ref string) error { return d.removeNetwork(ref) }
