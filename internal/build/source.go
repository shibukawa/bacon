//go:build windows

package build

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/moby/buildkit/solver/pb"

	"github.com/shibukawa/tct/internal/image"
	"github.com/shibukawa/tct/internal/vfs"
)

// source runs a source operation.
func (j *job) source(op *pb.SourceOp, p *pb.Platform, t *task) (r *ref, cached bool, err error) {
	scheme, rest, ok := strings.Cut(op.Identifier, "://")
	if !ok {
		return nil, false, fmt.Errorf("invalid source %q", op.Identifier)
	}
	switch scheme {
	case "docker-image":
		return j.imageSource(rest, op.Attrs, p, t)
	case "local":
		r, err = j.localSource(rest, op.Attrs, t)
	case "http", "https":
		r, err = j.httpSource(op.Identifier, op.Attrs, t)
	case "git":
		r, err = j.gitSource(rest, op.Attrs, t)
	default:
		err = fmt.Errorf("%s sources are not supported", scheme)
	}
	return r, false, err
}

// ---- images ----

func checkPlatform(os, arch string) error {
	if os != "" && os != "linux" || arch != "" && arch != image.Arch {
		return fmt.Errorf("platform %s/%s is not supported (linux/%s only)", os, arch, image.Arch)
	}
	return nil
}

func (j *job) imageSource(name string, attrs map[string]string, p *pb.Platform, t *task) (*ref, bool, error) {
	if p != nil {
		if err := checkPlatform(p.OS, p.Architecture); err != nil {
			return nil, false, fmt.Errorf("%s: %w", name, err)
		}
	}
	e := j.e
	pinned := strings.Contains(name, "@")
	if pinned || attrs[pb.AttrImageResolveMode] != pb.AttrImageResolveModeForcePull {
		if im, err := e.Store.Lookup(name); err == nil && e.haveLayers(im.Config.RootFS.DiffIDs) {
			return &ref{layers: im.Config.RootFS.DiffIDs}, true, nil
		}
	}
	type line struct {
		update func(cur, total int64)
		done   func()
	}
	lines := map[string]line{}
	im, err := e.Store.PullWith(j.ctx, name, image.PullOptions{
		Creds: j.credentials(), Hidden: true,
		Progress: func(id, status string, cur, total int64) {
			l, ok := lines[id]
			if !ok {
				l.update, l.done = t.status(id, total)
				lines[id] = l
			}
			switch status {
			case "Pull complete":
				l.update(cur, total)
				l.done()
			case "Already exists":
				l.done()
			default:
				l.update(cur, total)
			}
		},
	})
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", name, err)
	}
	return &ref{layers: im.Config.RootFS.DiffIDs}, false, nil
}

// resolveImage returns the digest and config of an image, preferring local
// images like docker does.
func (j *job) resolveImage(ctx context.Context, name, mode string) (string, []byte, error) {
	if mode != pb.AttrImageResolveModeForcePull {
		if im, err := j.e.Store.Lookup(name); err == nil && j.e.haveLayers(im.Config.RootFS.DiffIDs) {
			return im.Digest, compactJSON(im.RawConfig), nil
		}
	}
	dgst, cfg, err := j.e.Store.Resolve(ctx, name, j.credentials())
	if err != nil {
		return "", nil, fmt.Errorf("%s: %w", name, err)
	}
	return dgst, cfg, nil
}

// compactJSON undoes the indentation the image records are stored with.
func compactJSON(b []byte) []byte {
	var buf bytes.Buffer
	if json.Compact(&buf, b) != nil {
		return b
	}
	return buf.Bytes()
}

// ---- build contexts ----

func (j *job) localSource(name string, attrs map[string]string, t *task) (*ref, error) {
	opt := localOpt{name: name}
	for k, dst := range map[string]*[]string{
		pb.AttrIncludePatterns: &opt.include, pb.AttrExcludePatterns: &opt.exclude, pb.AttrFollowPaths: &opt.follows,
	} {
		if v := attrs[k]; v != "" {
			if err := json.Unmarshal([]byte(v), dst); err != nil {
				return nil, fmt.Errorf("invalid %s: %w", k, err)
			}
		}
	}
	src := j.contexts
	if src == nil {
		c, err := j.caller(attrs[pb.AttrLocalSessionID])
		if err != nil {
			return nil, err
		}
		src = sessionSource{c}
	}
	e := j.e
	key := ""
	var prev *tree
	var old *ref
	if sk := src.sharedKey(); sk != "" {
		key = hash("context", name, attrs[pb.AttrSharedKeyHint], sk)
		if refs := e.loadContext(key); refs != nil {
			old = refs
			if p, err := e.openTree(old, ""); err == nil {
				prev = p
				defer prev.close()
			}
		}
	}
	ctx, cancel := context.WithCancel(j.ctx)
	defer cancel()
	st, err := src.open(ctx, opt)
	if err != nil {
		return nil, err
	}
	update, done := t.status("transferring "+name+":", 0)
	var n int64
	var before *vfs.Inode
	if prev != nil {
		before = prev.root
	}
	id, err := e.receive(st, before, func(m int64) { n += m; update(n, 0) })
	if err != nil {
		return nil, fmt.Errorf("failed to load %s: %w", name, err)
	}
	done()
	r := &ref{layers: []string{id}}
	if key != "" {
		if err := e.saveRecord("contexts", key, name, []*ref{r}); err != nil {
			return nil, err
		}
	}
	e.mu.Lock()
	if old != nil && old.layers[0] != id {
		e.stale = append(e.stale, old.layers[0])
	}
	if key == "" {
		e.stale = append(e.stale, id)
	}
	e.mu.Unlock()
	return r, nil
}

// loadContext returns the previous version of a context.
func (e *Engine) loadContext(key string) *ref {
	b, err := os.ReadFile(e.dir("contexts", key+".json"))
	var r record
	if err != nil || json.Unmarshal(b, &r) != nil || len(r.Outputs) != 1 || r.Outputs[0] == nil || len(*r.Outputs[0]) != 1 || !e.haveLayers(*r.Outputs[0]) {
		return nil
	}
	return &ref{layers: *r.Outputs[0]}
}

// ---- ADD <url> ----

func (j *job) httpSource(u string, attrs map[string]string, t *task) (*ref, error) {
	for k := range attrs {
		switch k {
		case pb.AttrHTTPChecksum, pb.AttrHTTPFilename, pb.AttrHTTPPerm, pb.AttrHTTPUID, pb.AttrHTTPGID:
		default:
			return nil, fmt.Errorf("%s is not supported", k)
		}
	}
	num := func(key string, base int, def int64) (int64, error) {
		if attrs[key] == "" {
			return def, nil
		}
		n, err := strconv.ParseInt(attrs[key], base, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid %s: %w", key, err)
		}
		return n, nil
	}
	perm, err := num(pb.AttrHTTPPerm, 0, 0o600)
	if err != nil {
		return nil, err
	}
	uid, err := num(pb.AttrHTTPUID, 10, 0)
	if err != nil {
		return nil, err
	}
	gid, err := num(pb.AttrHTTPGID, 10, 0)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(j.ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return nil, fmt.Errorf("invalid response status %d", resp.StatusCode)
	}
	// The size must be known before the tar header is written.
	f, err := os.CreateTemp(filepath.Join(j.e.Store.Root, "tmp"), "http-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	update, done := t.status("downloading", resp.ContentLength)
	h := sha256.New()
	size, err := io.Copy(io.MultiWriter(f, h), &countReader{r: resp.Body, fn: func(n int64) { update(n, max(resp.ContentLength, 0)) }})
	if err != nil {
		return nil, err
	}
	done()
	sum := "sha256:" + hex.EncodeToString(h.Sum(nil))
	if want := attrs[pb.AttrHTTPChecksum]; want != "" && want != sum {
		return nil, fmt.Errorf("digest mismatch %s: %s", sum, want)
	}
	mtime := time.Unix(0, 0)
	if tm, err := http.ParseTime(resp.Header.Get("Last-Modified")); err == nil {
		mtime = tm
	}
	id, _, err := j.e.Store.AddLayer(func(w io.Writer) error {
		tw := tar.NewWriter(w)
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg, Name: httpFileName(u, attrs[pb.AttrHTTPFilename], resp), Size: size,
			Mode: perm & 0o7777, Uid: int(uid), Gid: int(gid), ModTime: mtime, Format: tar.FormatPAX,
		}); err != nil {
			return err
		}
		if _, err := io.Copy(tw, io.NewSectionReader(f, 0, size)); err != nil {
			return err
		}
		return tw.Close()
	})
	if err != nil {
		return nil, err
	}
	return j.temporary(id), nil
}

// temporary returns a ref for a source layer that no cache record mentions;
// it is deleted after the build unless a result contains it.
func (j *job) temporary(id string) *ref {
	j.e.mu.Lock()
	j.e.stale = append(j.e.stale, id)
	j.e.mu.Unlock()
	return &ref{layers: []string{id}}
}

type countReader struct {
	r  io.Reader
	n  int64
	fn func(int64)
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	c.fn(c.n)
	return n, err
}

func httpFileName(u, name string, resp *http.Response) string {
	if safeBase(name) {
		return name
	}
	if _, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition")); err == nil && safeBase(params["filename"]) {
		return params["filename"]
	}
	if p, err := url.Parse(u); err == nil {
		if b := path.Base(p.Path); safeBase(b) {
			return b
		}
	}
	return "download"
}

// ---- git ----

var commitID = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (j *job) gitSource(id string, attrs map[string]string, t *task) (*ref, error) {
	for k, v := range attrs {
		switch k {
		case pb.AttrFullRemoteURL, pb.AttrGitChecksum, pb.AttrGitSkipSubmodules, pb.AttrGitMTime, pb.AttrGitFetchByCommit,
			pb.AttrGitAdvice, pb.AttrGitDebugCommands:
		case pb.AttrAuthHeaderSecret, pb.AttrAuthTokenSecret, pb.AttrKnownSSHHosts, pb.AttrMountSSHSock:
			// Optional hints; the host's git uses its own credentials.
		case pb.AttrKeepGitDir:
			if v == "true" {
				return nil, errors.New("keeping the .git directory is not supported")
			}
		default:
			return nil, fmt.Errorf("%s is not supported", k)
		}
	}
	remote, frag, _ := strings.Cut(id, "#")
	if full := attrs[pb.AttrFullRemoteURL]; full != "" {
		remote = full
	} else {
		remote = "https://" + remote
	}
	gitRef, subdir, _ := strings.Cut(frag, ":")
	if gitRef == "" {
		gitRef = "HEAD"
	}
	if strings.HasPrefix(gitRef, "-") || strings.HasPrefix(remote, "-") {
		return nil, fmt.Errorf("invalid git source %q", id)
	}
	dir, err := os.MkdirTemp(filepath.Join(j.e.Store.Root, "tmp"), "git-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	git := func(stdout io.Writer, args ...string) error {
		cmd := exec.CommandContext(j.ctx, "git", append([]string{
			"-C", dir, "-c", "core.autocrlf=false", "-c", "core.eol=lf", "-c", "tar.umask=0022",
		}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_PROTOCOL_FROM_USER=0")
		cmd.Stdout = stdout
		var tail bytes.Buffer
		cmd.Stderr = io.MultiWriter(logWriter{t, 2}, &tail)
		if err := cmd.Run(); err != nil {
			if errors.Is(err, exec.ErrNotFound) {
				return errors.New("git sources need git on the host")
			}
			return fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(tail.String()))
		}
		return nil
	}
	if err := git(io.Discard, "init", "--quiet", "--bare"); err != nil {
		return nil, err
	}
	if err := git(io.Discard, "fetch", "--quiet", "--no-tags", "--depth=1", "--", remote, gitRef); err != nil {
		if j.ctx.Err() != nil {
			return nil, err
		}
		// Some servers refuse commits that are not the tip of a branch.
		if err := git(io.Discard, "fetch", "--quiet", "--", remote, "+refs/*:refs/*"); err != nil {
			return nil, err
		}
		if err := git(io.Discard, "update-ref", "FETCH_HEAD", gitRef); err != nil {
			return nil, err
		}
	}
	var out bytes.Buffer
	if err := git(&out, "rev-parse", "--verify", "FETCH_HEAD^{commit}"); err != nil {
		return nil, err
	}
	commit := strings.TrimSpace(out.String())
	if !commitID.MatchString(commit) {
		return nil, fmt.Errorf("unexpected commit ID %q", commit)
	}
	if want := attrs[pb.AttrGitChecksum]; want != "" && !strings.HasPrefix(commit, want) {
		return nil, fmt.Errorf("expected checksum to match %s, got %s", want, commit)
	}
	if attrs[pb.AttrGitSkipSubmodules] != "true" {
		out.Reset()
		if err := git(&out, "ls-tree", "--name-only", commit, ".gitmodules"); err != nil {
			return nil, err
		}
		if out.Len() > 0 {
			return nil, errors.New("git repositories with submodules are not supported")
		}
	}
	// The archive must match a checkout, whatever .gitattributes say.
	if err := os.MkdirAll(filepath.Join(dir, "info"), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "info", "attributes"), []byte("* -export-ignore -export-subst\n"), 0o644); err != nil {
		return nil, err
	}
	tree := commit
	if subdir = strings.Trim(path.Clean("/"+subdir), "/"); subdir != "" {
		tree += ":" + subdir
	}
	layer, _, err := j.e.Store.AddLayer(func(w io.Writer) error {
		pr, pw := io.Pipe()
		go func() { pw.CloseWithError(git(pw, "archive", "--format=tar", tree)) }()
		defer pr.Close()
		tr, tw := tar.NewReader(pr), tar.NewWriter(w)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				// Wait for git's exit status.
				if _, err := io.Copy(io.Discard, pr); err != nil {
					return err
				}
				return tw.Close()
			}
			if err != nil {
				return err
			}
			if h.Typeflag == tar.TypeXGlobalHeader {
				continue // the commit ID
			}
			if subdir != "" {
				h.ModTime = time.Unix(0, 0) // archives of bare trees carry the current time
			}
			h.Format = tar.FormatPAX
			if err := tw.WriteHeader(h); err != nil {
				return err
			}
			if _, err := io.Copy(tw, tr); err != nil {
				return err
			}
		}
	})
	if err != nil {
		return nil, err
	}
	return j.temporary(layer), nil
}
