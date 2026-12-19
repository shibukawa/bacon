package build

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"time"

	controlapi "github.com/moby/buildkit/api/services/control"
	apitypes "github.com/moby/buildkit/api/types"
	"github.com/moby/buildkit/client/buildid"
	gwclient "github.com/moby/buildkit/frontend/gateway/client"
	gwpb "github.com/moby/buildkit/frontend/gateway/pb"
	"github.com/moby/buildkit/session/grpchijack"
	"github.com/moby/buildkit/solver/pb"
	"github.com/moby/buildkit/util/grpcerrors"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/net/http2"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ---- running builds ----

// register makes a job visible to the client's other calls.
func (e *Engine) register(j *job) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.jobs[j.id] != nil {
		return fmt.Errorf("job ID %s exists", j.id)
	}
	e.jobs[j.id] = j
	close(e.newJobs)
	e.newJobs = make(chan struct{})
	return nil
}

// unregister forgets a finished job, after a moment for clients that ask for
// its status late.
func (e *Engine) unregister(j *job) {
	time.AfterFunc(10*time.Second, func() {
		e.mu.Lock()
		delete(e.jobs, j.id)
		e.mu.Unlock()
	})
}

// job finds a build, waiting for it to be started: clients send the calls
// that belong to a build in parallel.
func (e *Engine) job(ctx context.Context, id string) (*job, error) {
	if id == "" {
		return nil, errors.New("no build ID")
	}
	timeout := time.After(10 * time.Second)
	for {
		e.mu.Lock()
		j, more := e.jobs[id], e.newJobs
		e.mu.Unlock()
		if j != nil {
			return j, nil
		}
		select {
		case <-more:
		case <-timeout:
			return nil, status.Errorf(codes.NotFound, "no such job %s", id)
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
}

// ---- gRPC ----

// ServeSession accepts a client's session connection (POST /session).
func (e *Engine) ServeSession(w http.ResponseWriter, r *http.Request) error {
	return e.sessions.HandleHTTPRequest(r.Context(), w, r)
}

// ServeGRPC serves the BuildKit API on an upgraded connection (POST /grpc).
func (e *Engine) ServeGRPC(conn net.Conn) {
	gs := grpc.NewServer(
		grpc.UnaryInterceptor(grpcerrors.UnaryServerInterceptor),
		grpc.StreamInterceptor(grpcerrors.StreamServerInterceptor),
		grpc.MaxRecvMsgSize(64<<20), grpc.MaxSendMsgSize(64<<20),
	)
	controlapi.RegisterControlServer(gs, &control{e: e})
	gwpb.RegisterLLBBridgeServer(gs, &gateway{e: e})
	(&http2.Server{}).ServeConn(conn, &http2.ServeConnOpts{Handler: gs})
	gs.Stop()
}

type control struct {
	controlapi.UnimplementedControlServer
	e *Engine
}

func version() *apitypes.BuildkitVersion {
	return &apitypes.BuildkitVersion{Package: "github.com/moby/buildkit", Version: "v0.35.2", Revision: "bacon"}
}

func workers() []*apitypes.WorkerRecord {
	return []*apitypes.WorkerRecord{{
		ID: workerID, Labels: map[string]string{"org.mobyproject.buildkit.worker.executor": "bacon"},
		Platforms: pb.PlatformsFromSpec([]ocispecs.Platform{hostPlatform()}), BuildkitVersion: version(),
	}}
}

func (c *control) ListWorkers(context.Context, *controlapi.ListWorkersRequest) (*controlapi.ListWorkersResponse, error) {
	return &controlapi.ListWorkersResponse{Record: workers()}, nil
}

func (c *control) Info(context.Context, *controlapi.InfoRequest) (*controlapi.InfoResponse, error) {
	return &controlapi.InfoResponse{BuildkitVersion: version()}, nil
}

func (c *control) Session(stream controlapi.Control_SessionServer) error {
	conn, closed, opts := grpchijack.Hijack(stream)
	defer conn.Close()
	ctx, cancel := context.WithCancelCause(stream.Context())
	go func() {
		<-closed
		cancel(context.Canceled)
	}()
	return c.e.sessions.HandleConn(ctx, conn, opts)
}

func (c *control) Status(req *controlapi.StatusRequest, stream controlapi.Control_StatusServer) error {
	if err := stream.SendHeader(nil); err != nil {
		return err
	}
	j, err := c.e.job(stream.Context(), req.Ref)
	if err != nil {
		return err
	}
	return j.progress.follow(stream.Context(), stream.Send)
}

func (c *control) ListenBuildHistory(req *controlapi.BuildHistoryRequest, stream controlapi.Control_ListenBuildHistoryServer) error {
	if req.EarlyExit {
		return nil // there are no records
	}
	<-stream.Context().Done()
	return nil
}

func (c *control) DiskUsage(context.Context, *controlapi.DiskUsageRequest) (*controlapi.DiskUsageResponse, error) {
	us, err := c.e.DiskUsage()
	if err != nil {
		return nil, err
	}
	resp := &controlapi.DiskUsageResponse{}
	for _, u := range us {
		resp.Record = append(resp.Record, usageRecord(u))
	}
	return resp, nil
}

func usageRecord(u Usage) *controlapi.UsageRecord {
	typ := map[string]string{"mount": "exec.cachemount", "context": "source.local"}[u.Kind]
	if typ == "" {
		typ = "regular"
	}
	tm := timestamppb.New(u.Created)
	return &controlapi.UsageRecord{ID: u.ID, Size: u.Size, CreatedAt: tm, LastUsedAt: tm, UsageCount: 1, Description: u.Desc, RecordType: typ, Mutable: u.Kind == "mount"}
}

func (c *control) Prune(req *controlapi.PruneRequest, stream controlapi.Control_PruneServer) error {
	filters := slices.DeleteFunc(slices.Clone(req.Filter), func(f string) bool { return f == "" })
	if len(filters) > 0 || req.KeepDuration > 0 || req.ReservedSpace > 0 || req.MaxUsedSpace > 0 || req.MinFreeSpace > 0 {
		return errors.New("prune filters are not supported")
	}
	removed, _, err := c.e.Prune(req.All)
	if err != nil {
		return err
	}
	for _, u := range removed {
		if err := stream.Send(usageRecord(u)); err != nil {
			return err
		}
	}
	return nil
}

func (c *control) Solve(ctx context.Context, req *controlapi.SolveRequest) (*controlapi.SolveResponse, error) {
	exps := req.Exporters
	if len(exps) == 0 && req.ExporterDeprecated != "" {
		exps = []*controlapi.Exporter{{Type: req.ExporterDeprecated, Attrs: req.ExporterAttrsDeprecated}}
	}
	if err := checkExporters(exps); err != nil {
		return nil, err
	}
	inline := truthy(req.FrontendAttrs["build-arg:BUILDKIT_INLINE_CACHE"])
	for _, ce := range req.GetCache().GetExports() {
		if ce.Type != "inline" {
			return nil, fmt.Errorf("the cache export type %q is not supported (only inline)", ce.Type)
		}
		inline = true
	}
	e := c.e
	e.begin()
	defer e.end()
	j := e.newJob(ctx, req.Ref)
	j.session = req.Session
	j.opts, j.inputs = req.FrontendAttrs, req.FrontendInputs
	if err := e.register(j); err != nil {
		return nil, err
	}
	defer e.unregister(j)
	defer j.close()
	j.cache.inline = inline
	var from []string
	for _, ci := range req.GetCache().GetImports() {
		switch ref := ci.Attrs["ref"]; {
		case ci.Type == "registry" && ref != "":
			from = append(from, ref)
		default:
			j.warn(&controlapi.VertexWarning{Short: []byte(fmt.Sprintf("--cache-from type=%s is not supported (only images: type=registry,ref=IMAGE); ignored", ci.Type))})
		}
	}
	j.importCache(from)

	var res *buildResult
	var err error
	if req.Frontend == "" && (req.Definition == nil || len(req.Definition.Def) == 0) {
		// The frontend runs in the client and reports through the gateway.
		select {
		case <-j.returned:
			res, err = j.result, j.resErr
		case <-j.ctx.Done():
			err = context.Cause(j.ctx)
		}
	} else {
		res, err = j.solve(j.ctx, gwclient.SolveRequest{
			Definition: req.Definition, Frontend: req.Frontend, FrontendOpt: req.FrontendAttrs, FrontendInputs: req.FrontendInputs,
		})
	}
	if err != nil {
		return nil, err
	}
	resp, err := j.export(j.ctx, res, exps)
	if err != nil {
		return nil, err
	}
	return &controlapi.SolveResponse{ExporterResponse: resp}, nil
}

// ---- gateway: frontends running in the client ----

type gateway struct {
	gwpb.UnimplementedLLBBridgeServer
	e *Engine
}

func (g *gateway) job(ctx context.Context) (*job, error) {
	return g.e.job(ctx, buildid.FromIncomingContext(ctx))
}

func (g *gateway) Ping(context.Context, *gwpb.PingRequest) (*gwpb.PongResponse, error) {
	return &gwpb.PongResponse{FrontendAPICaps: gatewayCaps(), LLBCaps: llbCaps(), Workers: workers()}, nil
}

func (g *gateway) Inputs(ctx context.Context, _ *gwpb.InputsRequest) (*gwpb.InputsResponse, error) {
	j, err := g.job(ctx)
	if err != nil {
		return nil, err
	}
	return &gwpb.InputsResponse{Definitions: j.inputs}, nil
}

func (g *gateway) ResolveImageConfig(ctx context.Context, req *gwpb.ResolveImageConfigRequest) (*gwpb.ResolveImageConfigResponse, error) {
	j, err := g.job(ctx)
	if err != nil {
		return nil, err
	}
	if req.ResolverType != 0 {
		return nil, errors.New("OCI layouts are not supported")
	}
	dgst, cfg, err := j.resolveConfig(ctx, req.Ref, req.ResolveMode, specPlatform(req.Platform), req.LogName)
	if err != nil {
		return nil, err
	}
	return &gwpb.ResolveImageConfigResponse{Digest: dgst, Config: cfg, Ref: req.Ref}, nil
}

func specPlatform(p *pb.Platform) *ocispecs.Platform {
	if p == nil {
		return nil
	}
	s := p.Spec()
	return &s
}

func (g *gateway) ResolveSourceMeta(ctx context.Context, req *gwpb.ResolveSourceMetaRequest) (*gwpb.ResolveSourceMetaResponse, error) {
	j, err := g.job(ctx)
	if err != nil {
		return nil, err
	}
	if req.Source == nil {
		return nil, errors.New("no source")
	}
	const scheme = "docker-image://"
	id := req.Source.Identifier
	if len(id) <= len(scheme) || id[:len(scheme)] != scheme {
		return nil, fmt.Errorf("metadata of %s is not supported", id)
	}
	dgst, cfg, err := j.resolveConfig(ctx, id[len(scheme):], req.ResolveMode, specPlatform(req.Platform), req.LogName)
	if err != nil {
		return nil, err
	}
	return &gwpb.ResolveSourceMetaResponse{
		Source: pinImage(req.Source, dgst), Image: &gwpb.ResolveSourceImageResponse{Digest: dgst, Config: cfg},
	}, nil
}

// keep stores a result so that the client can refer to it.
func (j *job) keep(r gwclient.Reference) *gwpb.Ref {
	ref, _ := r.(*reference)
	if ref == nil {
		return &gwpb.Ref{}
	}
	id := newID()
	j.mu.Lock()
	j.refs[id] = ref
	j.mu.Unlock()
	return &gwpb.Ref{Id: id, Def: ref.def}
}

// find is the inverse of keep. The empty ID stands for scratch.
func (j *job) find(id string) (gwclient.Reference, error) {
	if id == "" {
		return nil, nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	r := j.refs[id]
	if r == nil {
		return nil, fmt.Errorf("return reference %q not found", id)
	}
	return r, nil
}

func (g *gateway) Solve(ctx context.Context, req *gwpb.SolveRequest) (*gwpb.SolveResponse, error) {
	j, err := g.job(ctx)
	if err != nil {
		return nil, err
	}
	res, err := j.solve(ctx, gwclient.SolveRequest{
		Evaluate: req.Evaluate, Definition: req.Definition, Frontend: req.Frontend, FrontendOpt: req.FrontendOpt, FrontendInputs: req.FrontendInputs,
	})
	if err != nil {
		return nil, err
	}
	out := &gwpb.Result{Metadata: res.Metadata}
	resp := &gwpb.SolveResponse{Result: out}
	switch {
	case res.Refs != nil:
		if !req.AllowResultReturn {
			return nil, errors.New("solve did not return default result")
		}
		refs := map[string]*gwpb.Ref{}
		ids := map[string]string{}
		for k, r := range res.Refs {
			refs[k] = j.keep(r)
			ids[k] = refs[k].Id
		}
		out.Result = &gwpb.Result_Refs{Refs: &gwpb.RefMap{Refs: refs}}
		if !req.AllowResultArrayRef {
			out.Result = &gwpb.Result_RefsDeprecated{RefsDeprecated: &gwpb.RefMapDeprecated{Refs: ids}}
		}
	default:
		r := j.keep(res.Ref)
		out.Result = &gwpb.Result_Ref{Ref: r}
		if !req.AllowResultArrayRef {
			out.Result = &gwpb.Result_RefDeprecated{RefDeprecated: r.Id}
		}
		if !req.AllowResultReturn {
			resp.Ref = r.Id
		}
	}
	return resp, nil
}

func (g *gateway) Return(ctx context.Context, req *gwpb.ReturnRequest) (*gwpb.ReturnResponse, error) {
	j, err := g.job(ctx)
	if err != nil {
		return nil, err
	}
	var res *buildResult
	var resErr error
	if e := req.Error; e != nil {
		resErr = grpcerrors.FromGRPC(status.ErrorProto(&spb.Status{Code: e.Code, Message: e.Message, Details: e.Details}))
	} else {
		if req.Result == nil {
			return nil, status.Error(codes.InvalidArgument, "result is required")
		}
		res = &buildResult{Metadata: req.Result.Metadata}
		refs := map[string]string{}
		switch r := req.Result.Result.(type) {
		case *gwpb.Result_RefDeprecated:
			res.Ref, err = j.find(r.RefDeprecated)
		case *gwpb.Result_Ref:
			res.Ref, err = j.find(r.Ref.GetId())
		case *gwpb.Result_RefsDeprecated:
			refs = r.RefsDeprecated.GetRefs()
		case *gwpb.Result_Refs:
			for k, v := range r.Refs.GetRefs() {
				refs[k] = v.GetId()
			}
		}
		if err != nil {
			return nil, err
		}
		for k, id := range refs {
			r, err := j.find(id)
			if err != nil {
				return nil, err
			}
			res.AddRef(k, r)
		}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	select {
	case <-j.returned:
		return nil, errors.New("the build has already returned")
	default:
	}
	j.result, j.resErr = res, resErr
	close(j.returned)
	return &gwpb.ReturnResponse{}, nil
}

func (g *gateway) ref(ctx context.Context, id string) (gwclient.Reference, error) {
	j, err := g.job(ctx)
	if err != nil {
		return nil, err
	}
	r, err := j.find(id)
	if err == nil && r == nil {
		r = &reference{j: j}
	}
	return r, err
}

func (g *gateway) Evaluate(ctx context.Context, req *gwpb.EvaluateRequest) (*gwpb.EvaluateResponse, error) {
	r, err := g.ref(ctx, req.Ref)
	if err != nil {
		return nil, err
	}
	if err := r.Evaluate(ctx); err != nil {
		return nil, err
	}
	return &gwpb.EvaluateResponse{}, nil
}

func (g *gateway) ReadFile(ctx context.Context, req *gwpb.ReadFileRequest) (*gwpb.ReadFileResponse, error) {
	r, err := g.ref(ctx, req.Ref)
	if err != nil {
		return nil, err
	}
	rr := gwclient.ReadRequest{Filename: req.FilePath}
	if req.Range != nil {
		rr.Range = &gwclient.FileRange{Offset: int(req.Range.Offset), Length: int(req.Range.Length)}
	}
	b, err := r.ReadFile(ctx, rr)
	if err != nil {
		return nil, err
	}
	return &gwpb.ReadFileResponse{Data: b}, nil
}

func (g *gateway) ReadDir(ctx context.Context, req *gwpb.ReadDirRequest) (*gwpb.ReadDirResponse, error) {
	r, err := g.ref(ctx, req.Ref)
	if err != nil {
		return nil, err
	}
	ents, err := r.ReadDir(ctx, gwclient.ReadDirRequest{Path: req.DirPath, IncludePattern: req.IncludePattern})
	if err != nil {
		return nil, err
	}
	return &gwpb.ReadDirResponse{Entries: ents}, nil
}

func (g *gateway) StatFile(ctx context.Context, req *gwpb.StatFileRequest) (*gwpb.StatFileResponse, error) {
	r, err := g.ref(ctx, req.Ref)
	if err != nil {
		return nil, err
	}
	st, err := r.StatFile(ctx, gwclient.StatRequest{Path: req.Path})
	if err != nil {
		return nil, err
	}
	return &gwpb.StatFileResponse{Stat: st}, nil
}

func (g *gateway) Warn(ctx context.Context, req *gwpb.WarnRequest) (*gwpb.WarnResponse, error) {
	j, err := g.job(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := digest.Parse(req.Digest); err != nil && req.Digest != "" {
		return nil, err
	}
	j.warn(&controlapi.VertexWarning{
		Vertex: req.Digest, Level: req.Level, Short: req.Short, Detail: req.Detail, Url: req.Url, Info: req.Info, Ranges: req.Ranges,
	})
	return &gwpb.WarnResponse{}, nil
}
