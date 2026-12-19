package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	"github.com/moby/buildkit/frontend/dockerfile/parser"
	"github.com/moby/buildkit/frontend/dockerfile/shell"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/vfs"
)

// docker diff, export and commit. The files of a container are in the memory
// of its process (package shim), which compares them with a fresh tree of the
// image (container.FilesChanges and FilesDiff).

// containerChanges is GET /containers/{id}/changes (docker diff).
func (s *Server) containerChanges(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	var out bytes.Buffer
	if err := c.files(container.FilesRequest{Op: container.FilesChanges}, nil, &out); err != nil {
		writeErr(w, err)
		return
	}
	var ch []vfs.Change
	if err := json.Unmarshal(out.Bytes(), &ch); err != nil {
		writeErr(w, fmt.Errorf("changes of container %s: %w", c.ID, err))
		return
	}
	writeJSON(w, 200, ch)
}

// containerExport is GET /containers/{id}/export (docker export).
func (s *Server) containerExport(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	w.Header().Set("Content-Type", "application/x-tar")
	if err := c.files(container.FilesRequest{Op: container.FilesExport}, nil, w); err != nil {
		if apiErr, ok := err.(*apiError); ok && apiErr.code == 409 {
			writeErr(w, err) // nothing was written
			return
		}
		fmt.Fprintf(os.Stderr, "bacon: export of container %.12s: %v\n", c.ID, err)
		panic(http.ErrAbortHandler) // the client must not take it for complete
	}
}

// emptyLayer is the size of a tar without entries.
const emptyLayer = 1024

// commit is POST /commit (docker commit).
func (s *Server) commit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	c, err := s.D.Lookup(q.Get("container"))
	if err != nil {
		writeErr(w, err)
		return
	}
	var over ContainerConfig
	if b, _ := io.ReadAll(r.Body); len(bytes.TrimSpace(b)) > 0 && string(bytes.TrimSpace(b)) != "null" {
		if err := json.Unmarshal(b, &over); err != nil {
			writeErr(w, badRequest("invalid container config: "+err.Error()))
			return
		}
	}
	name, err := repoTag(q.Get("repo"), q.Get("tag"))
	if err != nil {
		writeErr(w, err)
		return
	}
	// Like Docker, the container is paused meanwhile unless pause=false.
	if !q.Has("pause") || qbool(r, "pause") {
		if c.Pause() == nil {
			defer c.Unpause()
		}
	}
	diff, size, err := s.D.Store.AddLayer(func(w io.Writer) error {
		return c.files(container.FilesRequest{Op: container.FilesDiff}, nil, w)
	})
	if err != nil {
		writeErr(w, err)
		return
	}
	cfg := commitConfig(c, over)
	if err := applyChanges(cfg, q["changes"]); err != nil {
		writeErr(w, err)
		return
	}
	ep, cmd := c.command()
	h := history{
		Created: time.Now().UTC(), Author: q.Get("author"), Comment: q.Get("comment"),
		CreatedBy: strings.Join(append(append([]string{}, ep...), cmd...), " "), EmptyLayer: size <= emptyLayer,
	}
	var diffs []string
	if !h.EmptyLayer {
		diffs = []string{diff}
	}
	im, err := s.D.newImage(c.Image.RawConfig, c.Image.Config.RootFS.DiffIDs, diffs, cfg, h, map[string]any{"container": c.ID}, name)
	if err != nil {
		writeErr(w, err)
		return
	}
	c.event("commit", map[string]string{"comment": h.Comment, "imageID": im.ID, "imageRef": image.ShortName(name)})
	writeJSON(w, 201, map[string]string{"Id": im.ID})
}

// repoTag is the name of a new image, or "" for none.
func repoTag(repo, tag string) (string, error) {
	if repo == "" {
		if tag != "" {
			return "", badRequest("tag is specified without repository")
		}
		return "", nil
	}
	ref := repo
	if tag != "" {
		ref += ":" + tag
	}
	if image.ParseRef(ref).Digest != "" {
		return "", badRequest("refusing to create a tag with a digest reference")
	}
	return image.NormalizeName(ref), nil
}

// commitConfig is the config of the image that a commit makes: what the
// request sets, else what the container runs with.
func commitConfig(c *Ctr, over ContainerConfig) map[string]any {
	eff := c.effective()
	cfg := map[string]any{}
	var im map[string]json.RawMessage
	if json.Unmarshal(c.Image.RawConfig, &im) == nil {
		json.Unmarshal(im["config"], &cfg)
	}
	set := func(k string, v, dflt any, empty bool) {
		if empty {
			v = dflt
		}
		cfg[k] = v
	}
	set("User", over.User, eff.User, over.User == "")
	set("Env", mergeEnv(eff.Env, over.Env), nil, false)
	set("Cmd", over.Cmd, eff.Cmd, over.Cmd == nil)
	set("Entrypoint", over.Entrypoint, eff.Entrypoint, over.Entrypoint == nil)
	set("WorkingDir", over.WorkingDir, eff.WorkingDir, over.WorkingDir == "")
	set("ExposedPorts", merged(eff.ExposedPorts, over.ExposedPorts), nil, false)
	set("Volumes", merged(eff.Volumes, over.Volumes), nil, false)
	set("Labels", merged(eff.Labels, over.Labels), nil, false)
	set("StopSignal", over.StopSignal, eff.StopSignal, over.StopSignal == "")
	if over.Healthcheck != nil {
		cfg["Healthcheck"] = over.Healthcheck
	} else if eff.Healthcheck != nil {
		cfg["Healthcheck"] = eff.Healthcheck
	}
	return cfg
}

// history is an entry of the history of an image config.
type history struct {
	Created    time.Time `json:"created"`
	CreatedBy  string    `json:"created_by,omitempty"`
	Author     string    `json:"author,omitempty"`
	Comment    string    `json:"comment,omitempty"`
	EmptyLayer bool      `json:"empty_layer,omitempty"`
}

// newImage stores an image made of the layers base (of the config parent,
// may be nil) and more, with the given config and a history entry for the new
// layers. extra goes to the top level of the config.
func (d *Daemon) newImage(parent []byte, base, more []string, cfg map[string]any, h history, extra map[string]any, name string) (*image.Image, error) {
	top := map[string]any{}
	if len(parent) > 0 {
		if err := json.Unmarshal(parent, &top); err != nil {
			return nil, fmt.Errorf("invalid image config: %w", err)
		}
	}
	hist, _ := top["history"].([]any)
	hist = append(hist, h)
	diffs := append(append([]string{}, base...), more...)
	if diffs == nil {
		diffs = []string{}
	}
	top["architecture"], top["os"], top["created"] = image.Arch, "linux", h.Created
	top["config"], top["history"] = cfg, hist
	top["rootfs"] = map[string]any{"type": "layers", "diff_ids": diffs}
	delete(top, "container_config")
	delete(top, "container")
	delete(top, "comment")
	if h.Author != "" {
		top["author"] = h.Author
	} else {
		delete(top, "author")
	}
	if h.Comment != "" {
		top["comment"] = h.Comment
	}
	for k, v := range extra {
		top[k] = v
	}
	raw, err := json.Marshal(top)
	if err != nil {
		return nil, err
	}
	id := image.Digest(raw)
	im := &image.Image{ID: id, Digest: id, RawConfig: raw, Created: time.Now()}
	if err := json.Unmarshal(raw, &im.Config); err != nil {
		return nil, err
	}
	for _, l := range diffs {
		fi, err := os.Stat(d.Store.LayerPath(l))
		if err != nil {
			return nil, err
		}
		im.Size += fi.Size()
	}
	if name != "" {
		im.Names = []string{name}
	}
	if err := d.Store.Save(im); err != nil {
		return nil, err
	}
	if name != "" {
		d.event("image", "tag", im.ID, map[string]string{"name": image.ShortName(name)})
	}
	return im, nil
}

// commitCommands are the Dockerfile instructions that docker commit --change
// and docker import --change take.
var commitCommands = map[string]bool{
	"cmd": true, "entrypoint": true, "env": true, "expose": true, "healthcheck": true, "label": true,
	"onbuild": true, "stopsignal": true, "user": true, "volume": true, "workdir": true,
}

// applyChanges carries out Dockerfile instructions on an image config.
func applyChanges(cfg map[string]any, changes []string) error {
	cmdSet := false
	for _, line := range changes {
		if strings.TrimSpace(line) == "" {
			continue
		}
		res, err := parser.Parse(strings.NewReader(line))
		if err != nil {
			return badRequest(fmt.Sprintf("invalid change %q: %v", line, err))
		}
		for _, node := range res.AST.Children {
			if !commitCommands[strings.ToLower(node.Value)] {
				return badRequest(fmt.Sprintf("%s is not a valid change command", strings.ToUpper(node.Value)))
			}
			v, err := instructions.ParseInstruction(node)
			if err != nil {
				return badRequest(fmt.Sprintf("invalid change %q: %v", line, err))
			}
			if err := applyChange(cfg, v, &cmdSet); err != nil {
				return badRequest(fmt.Sprintf("invalid change %q: %v", line, err))
			}
		}
	}
	return nil
}

func cfgStrings(v any) []string {
	switch l := v.(type) {
	case []string:
		return l
	case []any:
		out := make([]string, 0, len(l))
		for _, x := range l {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func toSet(v any) map[string]any {
	out := map[string]any{}
	switch m := v.(type) {
	case map[string]any:
		for k, x := range m {
			out[k] = x
		}
	case map[string]struct{}:
		for k := range m {
			out[k] = struct{}{}
		}
	case map[string]string:
		for k, x := range m {
			out[k] = x
		}
	}
	return out
}

// applyChange carries out one instruction. cmdSet says that CMD came before.
func applyChange(cfg map[string]any, v any, cmdSet *bool) error {
	env := cfgStrings(cfg["Env"])
	expand := func(w string) (string, error) {
		s, _, err := shell.NewLex('\\').ProcessWord(w, shell.EnvsFromSlice(env))
		return s, err
	}
	if e, ok := v.(instructions.SupportsSingleWordExpansion); ok {
		if err := e.Expand(expand); err != nil {
			return err
		}
	}
	cmdLine := func(c instructions.ShellDependantCmdLine) []string {
		if !c.PrependShell {
			return c.CmdLine
		}
		sh := cfgStrings(cfg["Shell"])
		if len(sh) == 0 {
			sh = []string{"/bin/sh", "-c"}
		}
		return append(append([]string{}, sh...), strings.Join(c.CmdLine, " "))
	}
	switch c := v.(type) {
	case *instructions.CmdCommand:
		cfg["Cmd"] = cmdLine(c.ShellDependantCmdLine)
		*cmdSet = true
	case *instructions.EntrypointCommand:
		cfg["Entrypoint"] = cmdLine(c.ShellDependantCmdLine)
		if !*cmdSet {
			cfg["Cmd"] = nil // as in a Dockerfile
		}
	case *instructions.EnvCommand:
		var add []string
		for _, kv := range c.Env {
			add = append(add, kv.Key+"="+kv.Value)
		}
		cfg["Env"] = mergeEnv(env, add)
	case *instructions.ExposeCommand:
		ports := toSet(cfg["ExposedPorts"])
		for _, p := range c.Ports {
			if !strings.Contains(p, "/") {
				p += "/tcp"
			}
			ports[p] = struct{}{}
		}
		cfg["ExposedPorts"] = ports
	case *instructions.HealthCheckCommand:
		cfg["Healthcheck"] = c.Health
	case *instructions.LabelCommand:
		labels := toSet(cfg["Labels"])
		for _, kv := range c.Labels {
			labels[kv.Key] = kv.Value
		}
		cfg["Labels"] = labels
	case *instructions.OnbuildCommand:
		cfg["OnBuild"] = append(cfgStrings(cfg["OnBuild"]), c.Expression)
	case *instructions.StopSignalCommand:
		cfg["StopSignal"] = c.Signal
	case *instructions.UserCommand:
		cfg["User"] = c.User
	case *instructions.VolumeCommand:
		vols := toSet(cfg["Volumes"])
		for _, p := range c.Volumes {
			vols[p] = struct{}{}
		}
		cfg["Volumes"] = vols
	case *instructions.WorkdirCommand:
		p := c.Path
		if !path.IsAbs(p) {
			wd, _ := cfg["WorkingDir"].(string)
			p = path.Join("/", wd, p)
		}
		cfg["WorkingDir"] = p
	default:
		return fmt.Errorf("unsupported instruction %T", v)
	}
	return nil
}
