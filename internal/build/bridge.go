package build

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"

	controlapi "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/client/llb/sourceresolver"
	"github.com/moby/buildkit/frontend/dockerfile/builder"
	gwclient "github.com/moby/buildkit/frontend/gateway/client"
	gwpb "github.com/moby/buildkit/frontend/gateway/pb"
	"github.com/moby/buildkit/solver/pb"
	"github.com/moby/buildkit/util/apicaps"
	apicapspb "github.com/moby/buildkit/util/apicaps/pb"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	fstypes "github.com/tonistiigi/fsutil/types"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/linux"
)

// workerID names the only worker; docker's driver expects it to be "moby".
const workerID = "moby"

// unsupported lists the BuildKit capabilities that are not advertised.
var unsupported = map[apicaps.CapID]bool{
	pb.CapSourceGitKeepDir: true, pb.CapSourceGitHTTPAuth: true, pb.CapSourceGitKnownSSHHosts: true,
	pb.CapSourceGitMountSSHSock: true, pb.CapSourceGitSignatureVerify: true, pb.CapSourceGitMTime: true,
	pb.CapSourceGitBundle: true, pb.CapSourceGitCheckoutBundle: true,
	pb.CapSourceHTTPAuth: true, pb.CapSourceHTTPHeader: true, pb.CapSourceHTTPSignatureVerify: true,
	pb.CapSourceImageBlob: true, pb.CapSourceOCILayout: true, pb.CapSourceImageLayerLimit: true, pb.CapSourceImageChecksum: true,
	pb.CapSourceMetadataTransfer: true, pb.CapBuildOpLLBFileName: true,
	pb.CapExecMetaNetworkProxy: true, pb.CapExecMetaSecurityDeviceWhitelistV1: true, pb.CapExecMetaCDI: true,
	pb.CapExecMetaLinuxResources: true, pb.CapExecMountSSH: true,
	pb.CapRemoteCacheGHA: true, pb.CapRemoteCacheS3: true, pb.CapRemoteCacheAzBlob: true,
	pb.CapAnnotations: true, pb.CapAttestations: true, pb.CapSourceDateEpoch: true, pb.CapMultipleExporters: true,
	pb.CapSessionExporter: true, pb.CapSourcePolicy: true, pb.CapSourcePolicySession: true,
	pb.CapGCFreeSpaceFilter: true, pb.CapHistoryFilters: true,

	gwpb.CapImportCaches: true, gwpb.CapGatewayExec: true, gwpb.CapGatewayExecExtraHosts: true,
	gwpb.CapGatewayExecSecretEnv: true, gwpb.CapGatewayExecSignals: true, gwpb.CapGatewayExecFilesystem: true,
	gwpb.CapAttestations: true, gwpb.CapSourceMetaResolverImageAttestations: true,
	gwpb.CapSourceMetaResolverHTTPChecksumRequest: true,
}

func supportedCaps(all []*apicapspb.APICap) []*apicapspb.APICap {
	var out []*apicapspb.APICap
	for _, c := range all {
		if !unsupported[apicaps.CapID(c.ID)] {
			out = append(out, c)
		}
	}
	return out
}

func llbCaps() []*apicapspb.APICap     { return supportedCaps(pb.Caps.All()) }
func gatewayCaps() []*apicapspb.APICap { return supportedCaps(gwpb.Caps.All()) }

func hostPlatform() ocispecs.Platform {
	return ocispecs.Platform{OS: "linux", Architecture: image.Arch}
}

type buildResult = gwclient.Result

// bridge is the BuildKit client that a frontend running here talks to.
type bridge struct {
	j      *job
	opts   map[string]string
	inputs map[string]*pb.Definition
}

func (b *bridge) BuildOpts() gwclient.BuildOpts {
	return gwclient.BuildOpts{
		Opts: maps.Clone(b.opts), SessionID: b.j.session, Product: "bacon",
		Workers: []gwclient.WorkerInfo{{ID: workerID, Platforms: []ocispecs.Platform{hostPlatform()}}},
		LLBCaps: pb.Caps.CapSet(llbCaps()), Caps: gwpb.Caps.CapSet(gatewayCaps()),
	}
}

func (b *bridge) Inputs(ctx context.Context) (map[string]llb.State, error) {
	out := map[string]llb.State{}
	for k, def := range b.inputs {
		op, err := llb.NewDefinitionOp(def)
		if err != nil {
			return nil, err
		}
		out[k] = llb.NewState(op)
	}
	return out, nil
}

func (b *bridge) Solve(ctx context.Context, req gwclient.SolveRequest) (*buildResult, error) {
	return b.j.solve(ctx, req)
}

func (b *bridge) NewContainer(context.Context, gwclient.NewContainerRequest) (gwclient.Container, error) {
	return nil, errors.New("interactive build containers are not supported")
}

func (b *bridge) Warn(ctx context.Context, dgst digest.Digest, msg string, o gwclient.WarnOpts) error {
	b.j.warn(&controlapi.VertexWarning{
		Vertex: string(dgst), Level: int64(o.Level), Short: []byte(msg), Detail: o.Detail, Url: o.URL, Info: o.SourceInfo, Ranges: o.Range,
	})
	return nil
}

func (j *job) warn(w *controlapi.VertexWarning) {
	j.progress.add(&controlapi.StatusResponse{Warnings: []*controlapi.VertexWarning{w}})
}

// warnOnce shows a warning below a step of its own: buildx drops those that
// belong to none.
func (j *job) warnOnce(step, msg string) {
	j.mu.Lock()
	seen := j.warned[msg]
	if j.warned == nil {
		j.warned = map[string]bool{}
	}
	j.warned[msg] = true
	j.mu.Unlock()
	if seen {
		return
	}
	t := j.newTask(digest.FromString(step+msg), step, nil)
	t.start()
	j.warn(&controlapi.VertexWarning{Vertex: t.v.Digest, Level: 1, Short: []byte(msg)})
	t.finish(false, nil)
}

// importCaches takes the cache keys of images of --cache-from (cachefrom.go);
// other kinds of caches have no effect, which a warning says.
func (j *job) importCaches(deprecated []string, imports []*controlapi.CacheOptionsEntry) {
	refs := slices.Clone(deprecated)
	for _, c := range imports {
		if ref := c.Attrs["ref"]; c.Type == "registry" && ref != "" {
			refs = append(refs, ref)
			continue
		}
		r := c.Type
		for _, k := range []string{"ref", "src", "url"} {
			if v := c.Attrs[k]; v != "" {
				r = v
				break
			}
		}
		j.warnOnce("importing cache manifest from "+r, "--cache-from type="+c.Type+" was ignored: bacon takes the cache only from images (type=registry,ref=IMAGE)")
	}
	j.importCache(refs)
}

func (b *bridge) ResolveImageConfig(ctx context.Context, ref string, opt sourceresolver.Opt) (string, digest.Digest, []byte, error) {
	if opt.OCILayoutOpt != nil {
		return "", "", nil, errors.New("OCI layouts are not supported")
	}
	mode, p := "", (*ocispecs.Platform)(nil)
	if o := opt.ImageOpt; o != nil {
		mode, p = o.ResolveMode, o.Platform
	}
	dgst, cfg, err := b.j.resolveConfig(ctx, ref, mode, p, opt.LogName)
	return ref, digest.Digest(dgst), cfg, err
}

func (b *bridge) ResolveSourceMetadata(ctx context.Context, op *pb.SourceOp, opt sourceresolver.Opt) (*sourceresolver.MetaResponse, error) {
	name, ok := strings.CutPrefix(op.Identifier, "docker-image://")
	if !ok {
		return nil, fmt.Errorf("metadata of %s is not supported", op.Identifier)
	}
	_, dgst, cfg, err := b.ResolveImageConfig(ctx, name, opt)
	if err != nil {
		return nil, err
	}
	return &sourceresolver.MetaResponse{Op: pinImage(op, string(dgst)), Image: &sourceresolver.ResolveImageResponse{Digest: dgst, Config: cfg}}, nil
}

// pinImage adds the resolved digest to an image source.
func pinImage(op *pb.SourceOp, dgst string) *pb.SourceOp {
	op = op.CloneVT()
	if !strings.Contains(op.Identifier, "@") {
		op.Identifier += "@" + dgst
	}
	return op
}

func (j *job) resolveConfig(ctx context.Context, ref, mode string, p *ocispecs.Platform, logName string) (dgst string, cfg []byte, err error) {
	if p != nil {
		if err := checkPlatform(p.OS, p.Architecture); err != nil {
			return "", nil, fmt.Errorf("%s: %w", ref, err)
		}
	}
	if logName == "" {
		logName = "resolve image config for " + ref
	}
	t := j.newTask(digest.FromString(logName), logName, nil)
	t.start()
	defer func() { t.finish(false, err) }()
	return j.resolveImage(ctx, ref, mode)
}

// solve builds a definition or runs a frontend.
func (j *job) solve(ctx context.Context, req gwclient.SolveRequest) (*buildResult, error) {
	if req.Definition != nil && len(req.Definition.Def) > 0 {
		if req.Frontend != "" {
			return nil, errors.New("cannot solve with Definition and Frontend specified")
		}
		ed, err := j.load(req.Definition)
		if err != nil {
			return nil, err
		}
		r := &reference{j: j, def: req.Definition, edge: ed}
		if req.Evaluate {
			if err := r.Evaluate(ctx); err != nil {
				return nil, err
			}
		}
		res := gwclient.NewResult()
		res.SetRef(r)
		return res, nil
	}
	opts := maps.Clone(req.FrontendOpt)
	if opts == nil {
		opts = map[string]string{}
	}
	switch req.Frontend {
	case "":
		return gwclient.NewResult(), nil
	case "dockerfile.v0":
	case "gateway.v0":
		// The frontend image named by "# syntax=". Dockerfile frontends are
		// served by the one compiled in.
		src := image.ParseRef(opts["source"])
		if src.Registry != image.ParseRef("docker/dockerfile").Registry || src.Repo != "docker/dockerfile" && src.Repo != "docker/dockerfile-upstream" {
			return nil, fmt.Errorf("the frontend %q is not supported (only docker/dockerfile)", opts["source"])
		}
		if strings.Contains(src.Tag, "labs") {
			j.warnOnce("load the frontend "+opts["source"], "the experimental features of "+opts["source"]+" are not available: bacon builds with its own stable Dockerfile frontend")
		}
		if _, ok := opts["cmdline"]; !ok {
			opts["cmdline"] = opts["source"] // keeps the frontend from looking at "# syntax=" again
		}
	default:
		return nil, fmt.Errorf("invalid frontend: %s", req.Frontend)
	}
	return builder.Build(ctx, &bridge{j: j, opts: opts, inputs: req.FrontendInputs})
}

// ---- references ----

// reference is a lazily evaluated build result.
type reference struct {
	j    *job
	def  *pb.Definition
	edge edge
}

func (r *reference) eval(ctx context.Context) (*ref, error) {
	out, err := r.j.eval(ctx, r.edge)
	return out, wrapSource(err, r.def)
}

func (r *reference) Evaluate(ctx context.Context) error {
	_, err := r.eval(ctx)
	return err
}

func (r *reference) ToState() (llb.State, error) {
	op, err := llb.NewDefinitionOp(r.def)
	if err != nil {
		return llb.State{}, err
	}
	return llb.NewState(op), nil
}

func (r *reference) open(ctx context.Context) (*tree, error) {
	out, err := r.eval(ctx)
	if err != nil {
		return nil, err
	}
	return r.j.e.openTree(out, "")
}

func (r *reference) ReadFile(ctx context.Context, req gwclient.ReadRequest) ([]byte, error) {
	t, err := r.open(ctx)
	if err != nil {
		return nil, err
	}
	defer t.close()
	n, err := t.lookup(req.Filename)
	if err != nil {
		return nil, pathErr("open", req.Filename, err)
	}
	if n.IsDir() {
		return nil, pathErr("read", req.Filename, linux.EISDIR)
	}
	if n.Data == nil {
		return []byte{}, nil
	}
	off, size := int64(0), n.Size()
	if req.Range != nil {
		off = min(max(int64(req.Range.Offset), 0), size)
		size -= off
		if l := int64(req.Range.Length); l > 0 {
			size = min(size, l)
		}
	}
	return io.ReadAll(io.NewSectionReader(n.Data, off, size))
}

func (r *reference) StatFile(ctx context.Context, req gwclient.StatRequest) (*fstypes.Stat, error) {
	t, err := r.open(ctx)
	if err != nil {
		return nil, err
	}
	defer t.close()
	p, err := realPath(t.root, req.Path, true)
	if err != nil {
		return nil, err
	}
	n := at(t.root, p)
	if n == nil {
		return nil, pathErr("lstat", req.Path, linux.ENOENT)
	}
	return statOf(path.Base(p), n), nil
}

func (r *reference) ReadDir(ctx context.Context, req gwclient.ReadDirRequest) ([]*fstypes.Stat, error) {
	t, err := r.open(ctx)
	if err != nil {
		return nil, err
	}
	defer t.close()
	n, err := t.lookup(req.Path)
	if err != nil {
		return nil, pathErr("open", req.Path, err)
	}
	if !n.IsDir() {
		return nil, pathErr("readdir", req.Path, linux.ENOTDIR)
	}
	var out []*fstypes.Stat
	for _, name := range n.Names() {
		if req.IncludePattern != "" {
			ok, err := path.Match(req.IncludePattern, name)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		out = append(out, statOf(name, n.Child(name)))
	}
	return out, nil
}
