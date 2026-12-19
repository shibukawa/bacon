package build

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	controlapi "github.com/moby/buildkit/api/services/control"
	gwclient "github.com/moby/buildkit/frontend/gateway/client"
	"github.com/tonistiigi/fsutil"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/vfs"
)

// Options describes a build started in this process (bacon build and docker's
// classic build API).
type Options struct {
	// The context: a directory, a tar stream, or a URL.
	ContextDir string
	ContextTar io.Reader
	Remote     string
	// DockerfileDir is the directory of the Dockerfile; default: the context.
	DockerfileDir string
	Dockerfile    string // default "Dockerfile"

	Tags       []string
	BuildArgs  map[string]string
	Labels     map[string]string
	Target     string
	NoCache    bool
	Pull       bool
	ExtraHosts []string // host:ip
	Network    string
	Platform   string
	Secrets    map[string][]byte
	// Creds has the logins for pulling base images (X-Registry-Config).
	Creds image.Credentials
	// CacheFrom are images whose cache keys the build may use (see
	// cachefrom.go); InlineCache puts the keys into the new image, as the
	// build argument BUILDKIT_INLINE_CACHE does.
	CacheFrom   []string
	InlineCache bool
	// Progress receives the output in a plain, line-oriented form.
	Progress io.Writer
}

// Build runs a Dockerfile build and stores the image.
func (e *Engine) Build(ctx context.Context, o Options) (*image.Image, error) {
	e.begin()
	defer e.end()
	j := e.newJob(ctx, newID())
	j.secrets, j.creds = o.Secrets, o.Creds
	j.cache.inline = o.InlineCache || truthy(o.BuildArgs["BUILDKIT_INLINE_CACHE"])
	defer j.close()

	opts := map[string]string{"filename": "Dockerfile"}
	if o.Dockerfile != "" {
		opts["filename"] = filepath.ToSlash(o.Dockerfile)
	}
	set := func(k, v string) {
		if v != "" {
			opts[k] = v
		}
	}
	set("target", o.Target)
	set("platform", o.Platform)
	for k, v := range o.BuildArgs {
		opts["build-arg:"+k] = v
	}
	for k, v := range o.Labels {
		opts["label:"+k] = v
	}
	if o.NoCache {
		opts["no-cache"] = ""
	}
	if o.Pull {
		opts["image-resolve-mode"] = "pull"
	}
	if o.Network == "host" || o.Network == "none" {
		opts["force-network-mode"] = o.Network
	}
	var hosts []string
	for _, h := range o.ExtraHosts {
		i := strings.IndexAny(h, ":=")
		if i <= 0 {
			return nil, fmt.Errorf("invalid host %q", h)
		}
		hosts = append(hosts, h[:i]+"="+h[i+1:])
	}
	set("add-hosts", strings.Join(hosts, ","))

	src := dirSource{dirs: map[string]fsutil.FS{}}
	switch {
	case o.Remote != "":
		opts["context"] = o.Remote
	case o.ContextTar != nil:
		t, err := e.contextTree(o.ContextTar)
		if err != nil {
			return nil, fmt.Errorf("read build context: %w", err)
		}
		defer t.close()
		src.dirs["context"] = treeFS{t.root}
	default:
		dir, err := filepath.Abs(o.ContextDir)
		if err != nil {
			return nil, err
		}
		if src.dirs["context"], err = fsutil.NewFS(dir); err != nil {
			return nil, err
		}
		src.key = "dir:" + strings.ToLower(dir)
	}
	src.dirs["dockerfile"] = src.dirs["context"]
	if o.DockerfileDir != "" {
		fs, err := fsutil.NewFS(o.DockerfileDir)
		if err != nil {
			return nil, err
		}
		src.dirs["dockerfile"] = fs
	}
	if src.dirs["context"] == nil {
		delete(src.dirs, "context")
		delete(src.dirs, "dockerfile")
	}
	j.contexts = src

	var wg sync.WaitGroup
	if o.Progress != nil {
		wg.Go(func() { j.progress.follow(context.Background(), newPlainPrinter(o.Progress).print) })
	}
	defer wg.Wait()
	defer j.progress.close()
	j.importCache(o.CacheFrom)

	res, err := j.solve(j.ctx, gwclient.SolveRequest{Frontend: "dockerfile.v0", FrontendOpt: opts})
	if err != nil {
		return nil, err
	}
	out, err := j.pick(j.ctx, res)
	if err != nil {
		return nil, err
	}
	return j.exportImage(out, o.Tags)
}

// contextTree reads a possibly compressed tar into a tree. Its data stays in
// a temporary file until the tree is closed.
func (e *Engine) contextTree(r io.Reader) (*tree, error) {
	f, err := os.CreateTemp(filepath.Join(e.Store.Root, "tmp"), "context-*")
	if err != nil {
		return nil, err
	}
	t := &tree{root: vfs.NewDir(vfs.NewFS(""), 0o755), files: []*os.File{f}, tmp: []string{f.Name()}}
	fail := func(err error) (*tree, error) {
		t.close()
		return nil, err
	}
	dec, err := Decompress(r)
	if err != nil {
		return fail(err)
	}
	if _, err := io.Copy(f, dec); err != nil {
		return fail(err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fail(err)
	}
	if _, err := tar.NewReader(f).Next(); err != nil && err != io.EOF {
		return fail(errors.New("the context is not a tar archive"))
	}
	if err := vfs.Extract(t.root, f, nil); err != nil {
		return fail(err)
	}
	return t, nil
}

// plainPrinter writes progress events as text, like buildx's plain mode.
type plainPrinter struct {
	w    io.Writer
	nums map[string]int
	open map[string]bool // last log line is unfinished
}

func newPlainPrinter(w io.Writer) *plainPrinter {
	return &plainPrinter{w: w, nums: map[string]int{}, open: map[string]bool{}}
}

func (p *plainPrinter) print(ev *controlapi.StatusResponse) error {
	for _, v := range ev.Vertexes {
		if v.Started == nil {
			continue
		}
		n, seen := p.nums[v.Digest]
		if !seen {
			n = len(p.nums) + 1
			p.nums[v.Digest] = n
			fmt.Fprintf(p.w, "#%d %s\n", n, v.Name)
		}
		if v.Completed == nil {
			continue
		}
		if p.open[v.Digest] {
			fmt.Fprintln(p.w)
		}
		switch {
		case v.Error != "":
			fmt.Fprintf(p.w, "#%d ERROR: %s\n", n, v.Error)
		case v.Cached:
			fmt.Fprintf(p.w, "#%d CACHED\n", n)
		default:
			d := v.Completed.AsTime().Sub(v.Started.AsTime())
			fmt.Fprintf(p.w, "#%d DONE %ss\n", n, strconv.FormatFloat(d.Seconds(), 'f', 1, 64))
		}
	}
	for _, l := range ev.Logs {
		n := p.nums[l.Vertex]
		for _, line := range strings.SplitAfter(string(l.Msg), "\n") {
			if line == "" {
				continue
			}
			if !p.open[l.Vertex] {
				fmt.Fprintf(p.w, "#%d ", n)
			}
			io.WriteString(p.w, line)
			p.open[l.Vertex] = !strings.HasSuffix(line, "\n")
		}
	}
	for _, w := range ev.Warnings {
		fmt.Fprintf(p.w, "WARNING: %s\n", w.Short)
	}
	return nil
}
