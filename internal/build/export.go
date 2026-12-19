package build

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	controlapi "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/exporter/containerimage/exptypes"
	"github.com/moby/buildkit/session/filesync"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/vfs"
)

// checkExporters rejects unsupported outputs before any work is done.
func checkExporters(exps []*controlapi.Exporter) error {
	for _, ex := range exps {
		switch ex.Type {
		case "moby", "image":
			if v, _ := strconv.ParseBool(ex.Attrs["push"]); v {
				return errors.New("pushing images is not supported")
			}
		case "local", "tar":
		default:
			return fmt.Errorf("the output type %q is not supported (use image, local or tar)", ex.Type)
		}
	}
	return nil
}

// exported is the part of a result that goes into an image.
type exported struct {
	ref    *ref
	config []byte        // may be nil
	cache  []inlineEntry // cache keys to put into the image (inline cache)
}

// pick evaluates the single result of a build.
func (j *job) pick(ctx context.Context, res *buildResult) (*exported, error) {
	out := &exported{ref: &ref{}, config: res.Metadata[exptypes.ExporterImageConfigKey]}
	r, _ := res.Ref.(*reference)
	if len(res.Refs) > 0 {
		if len(res.Refs) > 1 {
			return nil, fmt.Errorf("builds for several platforms are not supported (linux/%s only)", image.Arch)
		}
		for k, v := range res.Refs {
			r, _ = v.(*reference)
			if c := res.Metadata[exptypes.ExporterImageConfigKey+"/"+k]; c != nil {
				out.config = c
			}
		}
	}
	if r != nil {
		var err error
		if out.ref, err = r.eval(ctx); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// export writes the result of a build to the requested outputs.
func (j *job) export(ctx context.Context, res *buildResult, exps []*controlapi.Exporter) (map[string]string, error) {
	out, err := j.pick(ctx, res)
	if err != nil {
		return nil, err
	}
	resp := map[string]string{}
	for i, ex := range exps {
		switch ex.Type {
		case "moby", "image":
			var names []string
			for _, n := range strings.Split(ex.Attrs["name"], ",") {
				if n = strings.TrimSpace(n); n != "" {
					names = append(names, n)
				}
			}
			im, err := j.exportImage(out, names)
			if err != nil {
				return nil, err
			}
			resp[exptypes.ExporterImageDigestKey] = im.ID
			resp[exptypes.ExporterImageConfigDigestKey] = im.ID
			if len(names) > 0 {
				resp[exptypes.ExporterImageNameKey] = strings.Join(names, ",")
			}
		case "local", "tar":
			if err := j.exportFiles(ctx, out.ref, ex.Type, i); err != nil {
				return nil, err
			}
		}
	}
	return resp, nil
}

func (j *job) exportImage(out *exported, names []string) (im *image.Image, err error) {
	t := j.newTask("", "exporting to image", nil)
	t.start()
	defer func() { t.finish(false, err) }()

	if j.cache.inline {
		out.cache = j.cache.entries(out.ref.layers)
	}
	raw, err := imageConfig(out)
	if err != nil {
		return nil, err
	}
	id := image.Digest(raw)
	_, done := t.status("writing image "+id, 0)
	im = &image.Image{ID: id, Digest: id, RawConfig: raw, Created: time.Now()}
	if err := json.Unmarshal(raw, &im.Config); err != nil {
		return nil, err
	}
	for _, d := range out.ref.layers {
		fi, err := os.Stat(j.e.Store.LayerPath(d))
		if err != nil {
			return nil, err
		}
		im.Size += fi.Size()
	}
	for _, n := range names {
		im.Names = append(im.Names, image.NormalizeName(n))
	}
	if err := j.e.Store.Save(im); err != nil {
		return nil, err
	}
	done()
	for _, n := range im.Names {
		_, done := t.status("naming to "+n, 0)
		done()
	}
	if j.e.OnImage != nil {
		j.e.OnImage(im, im.Names)
	}
	return im, nil
}

// imageConfig completes the config made by the frontend with the layers.
func imageConfig(out *exported) ([]byte, error) {
	cfg := out.config
	if cfg == nil {
		cfg = fmt.Appendf(nil, `{"architecture":%q,"os":"linux","config":{}}`, image.Arch)
	}
	m := map[string]json.RawMessage{}
	if err := json.Unmarshal(cfg, &m); err != nil {
		return nil, fmt.Errorf("invalid image config for export: %w", err)
	}
	var history []ocispecs.History
	if h := m["history"]; h != nil {
		if err := json.Unmarshal(h, &history); err != nil {
			return nil, fmt.Errorf("invalid image history: %w", err)
		}
	}
	// The history has one entry per layer plus those marked as empty.
	layers := len(out.ref.layers)
	n := 0
	for i := range history {
		if history[i].EmptyLayer {
			continue
		}
		if n == layers {
			history[i].EmptyLayer = true
			continue
		}
		n++
	}
	now := time.Now().UTC()
	for ; n < layers; n++ {
		history = append(history, ocispecs.History{Created: &now, Comment: "bacon"})
	}
	for i := range history {
		if history[i].Created == nil {
			history[i].Created = &now
		}
	}
	put := func(k string, v any) error {
		b, err := json.Marshal(v)
		m[k] = b
		return err
	}
	if history != nil {
		if err := put("history", history); err != nil {
			return nil, err
		}
	}
	diffIDs := out.ref.layers
	if diffIDs == nil {
		diffIDs = []string{}
	}
	if err := put("rootfs", map[string]any{"type": "layers", "diff_ids": diffIDs}); err != nil {
		return nil, err
	}
	if out.cache != nil {
		if err := put(inlineCacheKey, out.cache); err != nil {
			return nil, err
		}
	}
	if c := m["created"]; c == nil || string(c) == "null" {
		if err := put("created", now); err != nil {
			return nil, err
		}
	}
	return json.Marshal(m)
}

// exportFiles sends the file system to the client (docker build -o dir).
func (j *job) exportFiles(ctx context.Context, r *ref, kind string, index int) (err error) {
	t := j.newTask("", "exporting to client "+kind, nil)
	t.start()
	defer func() { t.finish(false, err) }()
	c, err := j.caller("")
	if err != nil {
		return err
	}
	tr, err := j.e.openTree(r, "")
	if err != nil {
		return err
	}
	defer tr.close()
	if kind == "local" {
		update, done := t.status("copying files", 0)
		err := filesync.CopyToCaller(ctx, treeFS{tr.root}, index, c, func(n int, last bool) { update(int64(n), 0) })
		if err == nil {
			done()
		}
		return err
	}
	_, done := t.status("sending tarball", 0)
	w, err := filesync.CopyFileWriter(ctx, nil, index, c)
	if err != nil {
		return err
	}
	if err := writeTar(w, tr.root); err != nil {
		w.Close()
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	done()
	return nil
}

func writeTar(w io.Writer, root *vfs.Inode) error {
	tw := tar.NewWriter(w)
	if err := vfs.WriteTar(tw, root); err != nil {
		return err
	}
	return tw.Close()
}
