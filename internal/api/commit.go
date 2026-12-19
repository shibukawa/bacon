package api

import (
	"archive/tar"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	"github.com/moby/buildkit/frontend/dockerfile/parser"
	"github.com/moby/buildkit/frontend/dockerfile/shell"

	"github.com/shibukawa/bacon/internal/build"
	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/image"
)

// Images from containers and files: docker commit, export, import and diff.

// containerChanges is GET /containers/{id}/changes (docker diff).
func (s *Server) containerChanges(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	var out strings.Builder
	if err := c.files(container.FilesRequest{Op: container.FilesChanges}, nil, &out); err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	io.WriteString(w, out.String())
}

// containerExport is GET /containers/{id}/export.
func (s *Server) containerExport(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	fw := &firstWrite{w: w}
	if err := c.files(container.FilesRequest{Op: container.FilesExport}, nil, fw); err != nil {
		if !fw.began {
			writeErr(w, err)
			return
		}
		fmt.Fprintf(os.Stderr, "bacon: export of container %.12s: %v\n", c.ID, err)
		panic(http.ErrAbortHandler) // the client must not take it for complete
	}
	c.event("export", nil)
}

// firstWrite sends the header of a tar once there is data, so that an error
// before that can still be reported.
type firstWrite struct {
	w     http.ResponseWriter
	began bool
}

func (f *firstWrite) Write(p []byte) (int, error) {
	if !f.began {
		f.began = true
		f.w.Header().Set("Content-Type", "application/x-tar")
		f.w.WriteHeader(200)
	}
	return f.w.Write(p)
}

// imageMeta is what a new image says besides its layers.
type imageMeta struct {
	author, comment string
	created         time.Time
	createdBy       string
}

// addImage makes an image with one more layer, on base if that is not nil.
func (d *Daemon) addImage(base *image.Image, config map[string]any, layer func(io.Writer) error, name string, meta imageMeta) (*image.Image, error) {
	diff, size, err := d.Store.AddLayer(layer)
	if err != nil {
		return nil, err
	}
	raw := map[string]any{"architecture": image.Arch, "os": "linux"}
	var layers []string
	var history []any
	if base != nil {
		var b map[string]any
		if err := json.Unmarshal(base.RawConfig, &b); err != nil {
			return nil, err
		}
		for _, k := range []string{"variant", "os.version", "architecture", "os"} {
			if v, ok := b[k]; ok {
				raw[k] = v
			}
		}
		history, _ = b["history"].([]any)
		layers, size = slices.Clone(base.Config.RootFS.DiffIDs), size+base.Size
	}
	when := meta.created.UTC().Format(time.RFC3339Nano)
	h := map[string]any{"created": when, "created_by": meta.createdBy}
	if meta.author != "" {
		raw["author"], h["author"] = meta.author, meta.author
	}
	if meta.comment != "" {
		// The image's own too, which docker inspect shows as Comment.
		raw["comment"], h["comment"] = meta.comment, meta.comment
	}
	raw["created"], raw["config"], raw["history"] = when, config, append(history, h)
	raw["rootfs"] = map[string]any{"type": "layers", "diff_ids": append(layers, diff)}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	id := image.Digest(b)
	im := &image.Image{ID: id, Digest: id, RawConfig: b, Created: time.Now(), Size: size}
	if err := json.Unmarshal(b, &im.Config); err != nil {
		return nil, err
	}
	if name != "" {
		im.Names = []string{image.NormalizeName(name)}
	}
	return im, d.Store.Save(im)
}

// configMap is a configuration as the JSON of an image has it.
func configMap(c ContainerConfig) (map[string]any, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	m := map[string]any{}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	// These are of a container only.
	for _, k := range []string{"Hostname", "Domainname", "AttachStdin", "AttachStdout", "AttachStderr", "Tty", "OpenStdin", "StdinOnce", "Image", "StopTimeout"} {
		delete(m, k)
	}
	return m, nil
}

// imageRef joins the parameters repo and tag.
func imageRef(repo, tag string) (string, error) {
	if repo == "" {
		if tag != "" {
			return "", badRequest("tag is specified without repository")
		}
		return "", nil
	}
	if image.ParseRef(repo).Digest != "" {
		return "", badRequest("invalid reference format: a name with a digest cannot be given")
	}
	if tag != "" {
		repo += ":" + tag
	}
	return repo, nil
}

// commit is POST /commit: an image of the files of a container.
func (s *Server) commit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	c, err := s.D.Lookup(q.Get("container"))
	if err != nil {
		writeErr(w, err)
		return
	}
	cfg := c.effective()
	var over ContainerConfig
	if err := json.NewDecoder(r.Body).Decode(&over); err != nil && err != io.EOF {
		writeErr(w, badRequest(err.Error()))
		return
	}
	overrideConfig(&cfg, over)
	if err := applyChanges(&cfg, q["changes"]); err != nil {
		writeErr(w, err)
		return
	}
	name, err := imageRef(q.Get("repo"), q.Get("tag"))
	if err != nil {
		writeErr(w, err)
		return
	}
	im, err := s.D.Commit(c, cfg, name, q.Get("author"), q.Get("comment"), !q.Has("pause") || qbool(r, "pause"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 201, map[string]string{"Id": im.ID})
}

// Commit makes an image of the container's files with the configuration cfg.
// With pause the container stands still meanwhile.
func (d *Daemon) Commit(c *Ctr, cfg ContainerConfig, name, author, comment string, pause bool) (*image.Image, error) {
	m, err := configMap(cfg)
	if err != nil {
		return nil, err
	}
	if pause {
		c.mu.Lock()
		if c.state == "running" && !c.paused && c.shim.Pause() == nil {
			c.paused = true
			defer func() {
				c.mu.Lock()
				c.unpauseLocked()
				c.mu.Unlock()
			}()
		}
		c.mu.Unlock()
	}
	im, err := d.addImage(c.Image, m, func(w io.Writer) error {
		return c.files(container.FilesRequest{Op: container.FilesLayer}, nil, w)
	}, name, imageMeta{author: author, comment: comment, created: time.Now(), createdBy: strings.Join(c.argv(), " ")})
	if err != nil {
		return nil, err
	}
	c.event("commit", map[string]string{"comment": comment, "imageID": im.ID, "imageRef": name})
	return im, nil
}

// overrideConfig puts the fields that over has into cfg.
func overrideConfig(cfg *ContainerConfig, over ContainerConfig) {
	cfg.User = cmp.Or(over.User, cfg.User)
	cfg.WorkingDir = cmp.Or(over.WorkingDir, cfg.WorkingDir)
	cfg.StopSignal = cmp.Or(over.StopSignal, cfg.StopSignal)
	if over.Entrypoint != nil {
		cfg.Entrypoint = over.Entrypoint
	}
	if over.Cmd != nil {
		cfg.Cmd = over.Cmd
	}
	if over.Healthcheck != nil {
		cfg.Healthcheck = over.Healthcheck
	}
	cfg.Env = mergeEnv(cfg.Env, over.Env)
	cfg.Labels = merged(cfg.Labels, over.Labels)
	cfg.ExposedPorts = merged(cfg.ExposedPorts, over.ExposedPorts)
	cfg.Volumes = merged(cfg.Volumes, over.Volumes)
}

// applyChanges carries out Dockerfile instructions that change only the
// configuration (docker commit --change, docker import --change).
func applyChanges(cfg *ContainerConfig, changes []string) error {
	if len(changes) == 0 {
		return nil
	}
	ast, err := parser.Parse(strings.NewReader(strings.Join(changes, "\n")))
	if err != nil {
		return badRequest("invalid change: " + err.Error())
	}
	lex := shell.NewLex(ast.EscapeToken)
	expand := func(word string) (string, error) {
		s, _, err := lex.ProcessWord(word, shell.EnvsFromSlice(cfg.Env))
		return s, err
	}
	shellForm := func(c instructions.ShellDependantCmdLine) []string {
		if c.PrependShell {
			return append([]string{"/bin/sh", "-c"}, c.CmdLine...)
		}
		return slices.Clone(c.CmdLine)
	}
	cfg.Labels, cfg.Volumes, cfg.ExposedPorts = maps.Clone(cfg.Labels), maps.Clone(cfg.Volumes), maps.Clone(cfg.ExposedPorts)
	for _, n := range ast.AST.Children {
		ins, err := instructions.ParseInstruction(n)
		if err != nil {
			return badRequest("invalid change: " + err.Error())
		}
		if e, ok := ins.(instructions.SupportsSingleWordExpansion); ok {
			if err := e.Expand(expand); err != nil {
				return badRequest("invalid change: " + err.Error())
			}
		}
		switch x := ins.(type) {
		case *instructions.EnvCommand:
			for _, kv := range x.Env {
				cfg.Env = mergeEnv(cfg.Env, []string{kv.Key + "=" + kv.Value})
			}
		case *instructions.LabelCommand:
			for _, kv := range x.Labels {
				cfg.Labels = merged(cfg.Labels, map[string]string{kv.Key: kv.Value})
			}
		case *instructions.CmdCommand:
			cfg.Cmd = shellForm(x.ShellDependantCmdLine)
		case *instructions.EntrypointCommand:
			cfg.Entrypoint = shellForm(x.ShellDependantCmdLine)
		case *instructions.ExposeCommand:
			for _, p := range x.Ports {
				if err := addPorts(map[string]bool{}, p); err != nil {
					return badRequest("invalid change: " + err.Error())
				}
				cfg.ExposedPorts = merged(cfg.ExposedPorts, map[string]struct{}{withProto(p): {}})
			}
		case *instructions.UserCommand:
			cfg.User = x.User
		case *instructions.VolumeCommand:
			for _, v := range x.Volumes {
				cfg.Volumes = merged(cfg.Volumes, map[string]struct{}{v: {}})
			}
		case *instructions.WorkdirCommand:
			cfg.WorkingDir = x.Path
		case *instructions.StopSignalCommand:
			cfg.StopSignal = x.Signal
		default:
			return badRequest(fmt.Sprintf("%s is not a valid change command", strings.ToUpper(n.Value)))
		}
	}
	return nil
}

// imageImport is POST /images/create?fromSrc= (docker import): an image of
// the files in a tar, from the body or a URL.
func (s *Server) imageImport(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	name, err := imageRef(q.Get("repo"), q.Get("tag"))
	var cfg ContainerConfig
	if err == nil {
		err = applyChanges(&cfg, q["changes"])
	}
	var config map[string]any
	if err == nil {
		config, err = configMap(cfg)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	body, from := io.Reader(r.Body), q.Get("fromSrc")
	if from != "-" {
		u, err := url.Parse(from)
		if err == nil && u.Scheme == "" {
			u, err = url.Parse("http://" + from)
		}
		if err != nil || u.Scheme != "http" && u.Scheme != "https" {
			writeErr(w, badRequest("invalid source "+from))
			return
		}
		req, err := http.NewRequestWithContext(r.Context(), "GET", u.String(), nil)
		if err != nil {
			writeErr(w, badRequest(err.Error()))
			return
		}
		res, err := http.DefaultClient.Do(req)
		if err == nil && res.StatusCode != 200 {
			res.Body.Close()
			err = errors.New(res.Status)
		}
		if err != nil {
			writeErr(w, &apiError{500, "download " + from + ": " + err.Error()})
			return
		}
		defer res.Body.Close()
		body = res.Body
	}
	tr, err := build.Decompress(body)
	if err != nil {
		writeErr(w, badRequest(err.Error()))
		return
	}
	im, err := s.D.addImage(nil, config, func(w io.Writer) error { return copyTar(w, tr) }, name,
		imageMeta{comment: cmp.Or(q.Get("message"), "Imported from "+from), created: time.Now()})
	if err != nil {
		writeErr(w, &apiError{500, err.Error()})
		return
	}
	s.D.event("image", "import", im.ID, map[string]string{"name": cmp.Or(name, im.ID)})
	jsonStream(w)(map[string]string{"status": im.ID})
}

// imagesSearch is GET /images/search.
func (s *Server) imagesSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	term := q.Get("term")
	if term == "" {
		writeErr(w, badRequest("missing term"))
		return
	}
	limit := 25
	if l := q.Get("limit"); l != "" && l != "0" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 || n > 100 {
			writeErr(w, badRequest("invalid limit "+l+": it must be from 1 to 100"))
			return
		}
		limit = n
	}
	filters, err := parseFilters(q.Get("filters"))
	if err != nil {
		writeErr(w, badRequest("invalid filters: "+err.Error()))
		return
	}
	var official, automated *bool
	stars := 0
	for k, vals := range filters {
		for _, v := range vals {
			switch k {
			case "is-official", "is-automated":
				b, err := strconv.ParseBool(v)
				if err != nil {
					writeErr(w, invalidFilter(k, v))
					return
				}
				if k == "is-official" {
					official = &b
				} else {
					automated = &b
				}
			case "stars":
				n, err := strconv.Atoi(v)
				if err != nil {
					writeErr(w, invalidFilter(k, v))
					return
				}
				stars = max(stars, n)
			default:
				writeErr(w, badRequest("invalid filter '"+k+"'"))
				return
			}
		}
	}
	found, err := image.Search(r.Context(), term, limit, registryAuth(r))
	if err != nil {
		writeErr(w, &apiError{500, err.Error()})
		return
	}
	found = slices.DeleteFunc(found, func(x image.SearchResult) bool {
		return official != nil && x.IsOfficial != *official || automated != nil && x.IsAutomated != *automated || x.StarCount < stars
	})
	writeJSON(w, 200, found)
}

// ---- small requests about a container ----

func (s *Server) containerPause(w http.ResponseWriter, r *http.Request) {
	if c := s.ctr(w, r); c != nil {
		noContent(w, c.Pause())
	}
}

func (s *Server) containerUnpause(w http.ResponseWriter, r *http.Request) {
	if c := s.ctr(w, r); c != nil {
		noContent(w, c.Unpause())
	}
}

func noContent(w http.ResponseWriter, err error) {
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(204)
}

func (s *Server) containerUpdate(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	var req UpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, badRequest(err.Error()))
		return
	}
	warnings, err := s.D.Update(c, req)
	if err != nil {
		writeErr(w, err)
		return
	}
	c.event("update", nil)
	writeJSON(w, 200, map[string]any{"Warnings": warnings})
}

// copyTar writes the files of a tar again in the form that layers have here.
func copyTar(w io.Writer, r io.Reader) error {
	tr, tw := tar.NewReader(r), tar.NewWriter(w)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return tw.Close()
		}
		if err != nil {
			return fmt.Errorf("read the archive: %w", err)
		}
		switch h.Typeflag {
		case tar.TypeXGlobalHeader:
			continue // of git archive
		case tar.TypeGNUSparse:
			h.Typeflag = tar.TypeReg
		}
		maps.DeleteFunc(h.PAXRecords, func(k, _ string) bool { return strings.HasPrefix(k, "GNU.sparse.") })
		h.Format = tar.FormatUnknown
		if h.PAXRecords != nil || h.Uid > 1<<21 || h.Gid > 1<<21 {
			h.Format = tar.FormatPAX
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return fmt.Errorf("read the archive: %w", err)
		}
	}
}
