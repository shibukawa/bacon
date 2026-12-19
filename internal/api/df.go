package api

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// systemDF implements GET /system/df (docker system df): the disk space of
// images, containers, volumes and the build cache. type=image and so on,
// which may be given more than once, leave out the others.
func (s *Server) systemDF(w http.ResponseWriter, r *http.Request) {
	types := r.URL.Query()["type"]
	want := func(t string) bool { return len(types) == 0 || slices.Contains(types, t) }
	for _, t := range types {
		if !slices.Contains([]string{"container", "image", "volume", "build-cache"}, t) {
			writeErr(w, badRequest("unknown type: "+t))
			return
		}
	}
	d := s.D
	ctrs := d.list()
	out := map[string]any{}

	if want("image") {
		ims, err := d.Store.Visible()
		if err != nil {
			writeErr(w, err)
			return
		}
		// How many images have each layer, and its size.
		users := map[string]int{}
		sizes := map[string]int64{}
		for _, im := range ims {
			for _, l := range uniq(im.Config.RootFS.DiffIDs) {
				users[l]++
				if _, ok := sizes[l]; !ok {
					if fi, err := os.Stat(d.Store.LayerPath(l)); err == nil {
						sizes[l] = fi.Size()
					}
				}
			}
		}
		var total int64
		for _, n := range sizes {
			total += n
		}
		list := []map[string]any{}
		for _, im := range ims {
			sum := imageSummary(im)
			var size, shared int64
			for _, l := range uniq(im.Config.RootFS.DiffIDs) {
				size += sizes[l]
				if users[l] > 1 {
					shared += sizes[l]
				}
			}
			n := 0
			for _, c := range ctrs {
				if c.Image.ID == im.ID {
					n++
				}
			}
			sum["Size"], sum["VirtualSize"], sum["SharedSize"], sum["Containers"] = size, size, shared, n
			list = append(list, sum)
		}
		out["LayersSize"], out["Images"] = total, list
	}

	if want("container") {
		list := []map[string]any{}
		for _, c := range ctrs {
			c.mu.Lock()
			state := c.state
			c.mu.Unlock()
			sum := c.summary(state)
			rw := dirSize(filepath.Join(d.Store.Root, "containers", c.ID, "upper"))
			sum["SizeRw"], sum["SizeRootFs"] = rw, rw+c.Image.Size
			list = append(list, sum)
		}
		out["Containers"] = list
	}

	if want("volume") {
		list := []map[string]any{}
		for _, v := range d.volumes() {
			refs := 0
			for _, c := range ctrs {
				for _, m := range c.mounts {
					if m.Volume == v.Name {
						refs++
						break
					}
				}
			}
			info := v.info(d)
			info["UsageData"] = map[string]int64{"Size": dirSize(v.path(d)), "RefCount": int64(refs)}
			list = append(list, info)
		}
		out["Volumes"] = list
	}

	if want("build-cache") {
		list := []map[string]any{}
		if d.Builder != nil {
			us, err := d.Builder.DiskUsage()
			if err != nil {
				writeErr(w, err)
				return
			}
			for _, u := range us {
				typ := map[string]string{"mount": "exec.cachemount", "context": "source.local"}[u.Kind]
				if typ == "" {
					typ = "regular"
				}
				tm := u.Created.UTC().Format(time.RFC3339Nano)
				list = append(list, map[string]any{
					"ID": u.ID, "Parents": []string{}, "Type": typ, "Description": u.Desc,
					"InUse": false, "Shared": false, "Size": u.Size,
					"CreatedAt": tm, "LastUsedAt": tm, "UsageCount": 1,
				})
			}
		}
		out["BuildCache"] = list
	}
	writeJSON(w, 200, out)
}

// uniq returns the strings without repeats, in their order.
func uniq(list []string) []string {
	var out []string
	for _, s := range list {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}
