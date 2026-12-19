package build

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	controlapi "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/auth"
	"github.com/moby/buildkit/session/secrets"
	"github.com/moby/buildkit/solver/errdefs"
	"github.com/moby/buildkit/solver/pb"
	digest "github.com/opencontainers/go-digest"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/vfs"
)

// job is one build.
type job struct {
	e      *Engine
	id     string
	ctx    context.Context
	cancel context.CancelCauseFunc

	// The client's session; empty for builds started in this process, which
	// set contexts and secrets instead.
	session  string
	contexts contextSource
	secrets  map[string][]byte
	creds    image.Credentials

	mu       sync.Mutex
	vertices map[digest.Digest]*vertex
	refs     map[string]*reference // results handed out over gRPC
	opts     map[string]string     // frontend options
	inputs   map[string]*pb.Definition
	returned chan struct{} // closed when the client's frontend finished
	result   *buildResult
	resErr   error

	warned map[string]bool // see warnOnce

	progress progressLog
	cache    buildCache // cache keys of --cache-from and for the inline cache
}

func newID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (e *Engine) newJob(ctx context.Context, id string) *job {
	j := &job{
		e: e, id: id, vertices: map[digest.Digest]*vertex{}, refs: map[string]*reference{},
		returned: make(chan struct{}), progress: progressLog{more: make(chan struct{})},
	}
	j.ctx, j.cancel = context.WithCancelCause(ctx)
	return j
}

// close ends the build's progress stream and its evaluations.
func (j *job) close() {
	j.cancel(context.Canceled)
	j.mu.Lock()
	vs := make([]*vertex, 0, len(j.vertices))
	for _, v := range j.vertices {
		vs = append(vs, v)
	}
	j.mu.Unlock()
	for _, v := range vs {
		v.running.Wait()
	}
	j.progress.close()
}

// caller returns the client's session.
func (j *job) caller(id string) (session.Caller, error) {
	if id == "" {
		id = j.session
	}
	if id == "" {
		return nil, errors.New("the build has no client session")
	}
	return j.e.sessions.Get(j.ctx, id, false)
}

func (j *job) credentials() image.Credentials {
	if j.session == "" {
		return j.creds
	}
	get := auth.CredentialsFunc(j.ctx, j.e.sessions, session.NewGroup(j.session))
	return func(host string) (string, string, error) {
		_, user, secret, err := get(host)
		return user, secret, err
	}
}

func (j *job) secret(id string) ([]byte, error) {
	if j.session == "" {
		if b, ok := j.secrets[id]; ok {
			return b, nil
		}
		return nil, fmt.Errorf("secret %s: %w", id, secrets.ErrNotFound)
	}
	c, err := j.caller("")
	if err != nil {
		return nil, err
	}
	return secrets.GetSecret(j.ctx, c, id)
}

// ---- progress ----

// progressLog keeps the events of a build for any number of readers.
type progressLog struct {
	mu     sync.Mutex
	events []*controlapi.StatusResponse
	more   chan struct{} // closed and replaced when events are added
	done   bool
}

func (p *progressLog) add(ev *controlapi.StatusResponse) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.done {
		p.events = append(p.events, ev)
		close(p.more)
		p.more = make(chan struct{})
	}
}

func (p *progressLog) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.done {
		p.done = true
		close(p.more)
	}
}

// follow calls fn for all events until the build ends.
func (p *progressLog) follow(ctx context.Context, fn func(*controlapi.StatusResponse) error) error {
	for i := 0; ; {
		p.mu.Lock()
		evs, more, done := p.events[i:], p.more, p.done
		p.mu.Unlock()
		for _, ev := range evs {
			if err := fn(ev); err != nil {
				return err
			}
		}
		i += len(evs)
		if done {
			return nil
		}
		select {
		case <-more:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

// task reports the progress of one vertex.
type task struct {
	j *job
	v *controlapi.Vertex
}

func (j *job) newTask(dgst digest.Digest, name string, inputs []string) *task {
	if dgst == "" {
		dgst = digest.FromString(newID())
	}
	return &task{j: j, v: &controlapi.Vertex{Digest: string(dgst), Name: name, Inputs: inputs}}
}

func (t *task) send() {
	t.j.progress.add(&controlapi.StatusResponse{Vertexes: []*controlapi.Vertex{t.v.CloneVT()}})
}

func (t *task) start() {
	t.v.Started = timestamppb.Now()
	t.send()
}

func (t *task) finish(cached bool, err error) {
	t.v.Completed, t.v.Cached = timestamppb.Now(), cached
	if err != nil {
		t.v.Error = err.Error()
	}
	t.send()
}

func (t *task) log(stream int64, b []byte) {
	t.j.progress.add(&controlapi.StatusResponse{Logs: []*controlapi.VertexLog{{
		Vertex: t.v.Digest, Timestamp: timestamppb.Now(), Stream: stream, Msg: slices.Clone(b),
	}}})
}

// status starts a progress line and returns functions to update and end it.
func (t *task) status(id string, total int64) (update func(cur, total int64), done func()) {
	started := timestamppb.Now()
	var mu sync.Mutex
	var last time.Time
	var cur int64
	send := func(completed bool) {
		s := &controlapi.VertexStatus{ID: id, Vertex: t.v.Digest, Current: cur, Total: total, Timestamp: timestamppb.Now(), Started: started}
		if completed {
			s.Completed = s.Timestamp
		}
		t.j.progress.add(&controlapi.StatusResponse{Statuses: []*controlapi.VertexStatus{s}})
	}
	send(false)
	return func(c, n int64) {
			mu.Lock()
			defer mu.Unlock()
			cur, total = c, n
			if time.Since(last) > 100*time.Millisecond {
				last = time.Now()
				send(false)
			}
		}, func() {
			mu.Lock()
			defer mu.Unlock()
			send(true)
		}
}

// logWriter turns a process's output into log events.
type logWriter struct {
	t      *task
	stream int64
}

func (w logWriter) Write(p []byte) (int, error) {
	w.t.log(w.stream, p)
	return len(p), nil
}

// ---- vertices ----

// vertex is an LLB operation of a job. It runs at most once per job.
type vertex struct {
	dgst   digest.Digest
	op     *pb.Op
	meta   *pb.OpMetadata
	name   string
	inputs []edge

	running sync.WaitGroup
	once    sync.Once
	done    chan struct{}
	outs    []*ref
	err     error
}

type edge struct {
	v     *vertex
	index int
}

// load registers the operations of a definition and returns its result;
// the zero edge stands for scratch.
func (j *job) load(def *pb.Definition) (edge, error) {
	if def == nil || len(def.Def) == 0 {
		return edge{}, nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	var last edge
	var added []*controlapi.Vertex
	for i, b := range def.Def {
		dgst := digest.FromBytes(b)
		if v := j.vertices[dgst]; v != nil && i < len(def.Def)-1 {
			continue
		}
		op := &pb.Op{}
		if err := op.UnmarshalVT(b); err != nil {
			return edge{}, fmt.Errorf("failed to parse llb proto op: %w", err)
		}
		v := &vertex{dgst: dgst, op: op, meta: def.Metadata[string(dgst)], done: make(chan struct{})}
		for _, in := range op.Inputs {
			iv := j.vertices[digest.Digest(in.Digest)]
			if iv == nil {
				return edge{}, fmt.Errorf("invalid missing input digest %s", in.Digest)
			}
			v.inputs = append(v.inputs, edge{iv, int(in.Index)})
		}
		if i == len(def.Def)-1 {
			// The last entry only names the result.
			if len(v.inputs) != 1 {
				return edge{}, errors.New("invalid definition: no result")
			}
			last = v.inputs[0]
			break
		}
		v.name = v.meta.GetDescription()["llb.customname"]
		if v.name == "" {
			v.name = opName(op)
		}
		j.vertices[dgst] = v
		cv := &controlapi.Vertex{Digest: string(dgst), Name: v.name, ProgressGroup: v.meta.GetProgressGroup()}
		for _, in := range op.Inputs {
			cv.Inputs = append(cv.Inputs, in.Digest)
		}
		added = append(added, cv)
	}
	if len(added) > 0 {
		j.progress.add(&controlapi.StatusResponse{Vertexes: added})
	}
	return last, nil
}

func opName(op *pb.Op) string {
	switch o := op.Op.(type) {
	case *pb.Op_Source:
		return o.Source.Identifier
	case *pb.Op_Exec:
		return strings.Join(o.Exec.GetMeta().GetArgs(), " ")
	case *pb.Op_File:
		var names []string
		for _, a := range o.File.Actions {
			switch a := a.Action.(type) {
			case *pb.FileAction_Copy:
				names = append(names, fmt.Sprintf("copy %s %s", a.Copy.Src, a.Copy.Dest))
			case *pb.FileAction_Mkdir:
				names = append(names, "mkdir "+a.Mkdir.Path)
			case *pb.FileAction_Mkfile:
				names = append(names, "mkfile "+a.Mkfile.Path)
			case *pb.FileAction_Rm:
				names = append(names, "rm "+a.Rm.Path)
			case *pb.FileAction_Symlink:
				names = append(names, "symlink "+a.Symlink.Newpath)
			}
		}
		return strings.Join(names, ", ")
	case *pb.Op_Merge:
		return "merge"
	case *pb.Op_Diff:
		return "diff"
	case *pb.Op_Passthrough:
		return "passthrough"
	}
	return "build"
}

// eval returns the value of an edge, running what it depends on.
func (j *job) eval(ctx context.Context, ed edge) (*ref, error) {
	if ed.v == nil {
		return &ref{}, nil
	}
	v := ed.v
	v.once.Do(func() {
		v.running.Add(1)
		go func() {
			defer v.running.Done()
			defer close(v.done)
			v.outs, v.err = j.run(v)
		}()
	})
	select {
	case <-v.done:
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	if v.err != nil {
		return nil, v.err
	}
	if ed.index < 0 || ed.index >= len(v.outs) || v.outs[ed.index] == nil {
		return nil, fmt.Errorf("%s has no output %d", v.name, ed.index)
	}
	return v.outs[ed.index], nil
}

// run evaluates the inputs of v in parallel and then v itself.
func (j *job) run(v *vertex) ([]*ref, error) {
	ins := make([]*ref, len(v.inputs))
	errs := make([]error, len(v.inputs))
	var wg sync.WaitGroup
	for i, in := range v.inputs {
		wg.Go(func() { ins[i], errs[i] = j.eval(j.ctx, in) })
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	if j.ctx.Err() != nil {
		return nil, context.Cause(j.ctx)
	}
	var inputs []string
	for _, in := range v.op.Inputs {
		inputs = append(inputs, in.Digest)
	}
	t := j.newTask(v.dgst, v.name, inputs)
	t.v.ProgressGroup = v.meta.GetProgressGroup()
	t.start()
	outs, cached, err := j.runOp(v, ins, t)
	if err != nil && j.ctx.Err() != nil {
		err = context.Cause(j.ctx)
	}
	t.finish(cached, err)
	if err != nil {
		return nil, errdefs.WrapVertex(err, v.dgst)
	}
	return outs, nil
}

func (j *job) runOp(v *vertex, ins []*ref, t *task) (outs []*ref, cached bool, err error) {
	one := func(r *ref, err error) ([]*ref, bool, error) { return []*ref{r}, false, err }
	switch op := v.op.Op.(type) {
	case *pb.Op_Source:
		r, cached, err := j.source(op.Source, v.op.Platform, t)
		return []*ref{r}, cached, err
	case *pb.Op_Merge:
		return one(mergeRefs(ins))
	case *pb.Op_Diff:
		return one(diffRefs(op.Diff, ins))
	case *pb.Op_Passthrough:
		for _, i := range op.Passthrough.Outputs {
			if i < 0 || int(i) >= len(ins) {
				return nil, false, fmt.Errorf("invalid passthrough input %d", i)
			}
			outs = append(outs, ins[i])
		}
		return outs, false, nil
	case *pb.Op_File, *pb.Op_Exec:
	default:
		return nil, false, fmt.Errorf("unsupported operation %T", op)
	}

	key, err := j.cacheKey(v, ins)
	if err != nil {
		return nil, false, fmt.Errorf("failed to compute cache key: %w", err)
	}
	if !v.meta.GetIgnoreCache() {
		if outs := j.e.loadRecord(key); outs != nil {
			j.cache.ranStep(key, outs)
			return outs, true, nil
		}
		if outs := j.cache.fromImages(key); outs != nil {
			if err := j.e.saveRecord("records", key, v.name, outs); err != nil {
				return nil, false, err
			}
			j.cache.ranStep(key, outs)
			return outs, true, nil
		}
	}
	if f := v.op.GetFile(); f != nil {
		outs, err = j.fileOp(f, ins)
	} else {
		outs, err = j.exec(v.op.GetExec(), ins, t)
	}
	if err != nil {
		return nil, false, err
	}
	if err := j.e.saveRecord("records", key, v.name, outs); err != nil {
		return nil, false, err
	}
	j.cache.ranStep(key, outs)
	return outs, false, nil
}

// cacheKey identifies an operation by its definition and the contents it can
// observe. Files that are only copied or bind mounted count with their
// contents but not their times, so a fresh checkout hits the cache.
func (j *job) cacheKey(v *vertex, ins []*ref) (string, error) {
	op := v.op.CloneVT()
	op.Inputs = nil
	op.Constraints = nil
	if x := op.GetExec(); x != nil && x.Meta != nil {
		x.Meta.ProxyEnv = nil
	}
	def, err := op.MarshalVT()
	if err != nil {
		return "", err
	}
	parts := []string{image.Arch, string(def)}

	whole := make([]bool, len(ins)) // inputs that count entirely
	trees := make([]*tree, len(ins))
	defer func() {
		for _, t := range trees {
			if t != nil {
				t.close()
			}
		}
	}()
	open := func(i int64) (*vfs.Inode, error) {
		if trees[i] == nil {
			t, err := j.e.openTree(ins[i], "")
			if err != nil {
				return nil, err
			}
			trees[i] = t
		}
		return trees[i].root, nil
	}
	use := func(i int64) {
		if i >= 0 && int(i) < len(ins) {
			whole[i] = true
		}
	}
	if f := op.GetFile(); f != nil {
		useOwner := func(o *pb.ChownOpt) {
			for _, u := range []*pb.UserOpt{o.GetUser(), o.GetGroup()} {
				if n := u.GetByName(); n != nil {
					use(n.Input)
				}
			}
		}
		for _, a := range f.Actions {
			use(a.Input)
			useOwner(a.GetCopy().GetOwner())
			useOwner(a.GetMkdir().GetOwner())
			useOwner(a.GetMkfile().GetOwner())
			useOwner(a.GetSymlink().GetOwner())
		}
		for _, a := range f.Actions {
			c, i := a.GetCopy(), a.SecondaryInput
			if c == nil || i < 0 || int(i) >= len(ins) || whole[i] {
				continue
			}
			root, err := open(i)
			if err != nil {
				return "", err
			}
			h, err := j.e.hashSources(j.ctx, root, c)
			if err != nil {
				return "", err
			}
			parts = append(parts, "source", h)
		}
	} else {
		for _, m := range op.GetExec().Mounts {
			if m.Input < 0 || int(m.Input) >= len(ins) || m.MountType == pb.MountType_CACHE {
				continue
			}
			if m.Dest == "/" || !m.Readonly || m.Output >= 0 {
				use(m.Input)
			}
		}
		for _, m := range op.GetExec().Mounts {
			if m.Input < 0 || int(m.Input) >= len(ins) || m.MountType != pb.MountType_BIND || whole[m.Input] {
				continue
			}
			root, err := open(m.Input)
			if err != nil {
				return "", err
			}
			h, err := j.e.hashSources(j.ctx, root, &pb.FileActionCopy{Src: m.Selector, FollowSymlink: true, Timestamp: -1, Mode: -1})
			if err != nil {
				return "", err
			}
			parts = append(parts, "mount", h)
		}
	}
	for i, w := range whole {
		if w {
			parts = append(parts, "input"+strconv.Itoa(i), ins[i].key())
		}
	}
	return hash("op", parts...), nil
}

// ---- merge and diff ----

func isPrefix(a, b []string) bool { return len(a) <= len(b) && slices.Equal(a, b[:len(a)]) }

// mergeRefs stacks trees. Layers describe changes, so stacking layers does.
func mergeRefs(ins []*ref) (*ref, error) {
	out := &ref{}
	for _, in := range ins {
		if isPrefix(out.layers, in.layers) {
			out = &ref{layers: slices.Clone(in.layers)}
		} else {
			out.layers = append(out.layers, in.layers...)
		}
	}
	return out, nil
}

func diffRefs(op *pb.DiffOp, ins []*ref) (*ref, error) {
	get := func(i int64) (*ref, error) {
		if i == -1 {
			return &ref{}, nil
		}
		if i < 0 || int(i) >= len(ins) {
			return nil, fmt.Errorf("invalid diff input %d", i)
		}
		return ins[i], nil
	}
	lower, err := get(op.GetLower().GetInput())
	if err != nil {
		return nil, err
	}
	upper, err := get(op.GetUpper().GetInput())
	if err != nil {
		return nil, err
	}
	if !isPrefix(lower.layers, upper.layers) {
		return nil, errors.New("diff of unrelated file systems is not supported")
	}
	return &ref{layers: slices.Clone(upper.layers[len(lower.layers):])}, nil
}

// ---- file operations ----

func (j *job) fileOp(f *pb.FileOp, ins []*ref) ([]*ref, error) {
	var opened []*tree // read-only views of the inputs
	defer func() {
		for _, t := range opened {
			if t != nil {
				t.close()
			}
		}
	}()
	opened = make([]*tree, len(ins))
	view := func(i int64) (*vfs.Inode, error) {
		if i < 0 {
			return vfs.NewDir(vfs.NewFS(""), 0o755), nil
		}
		if int(i) >= len(ins) {
			return nil, fmt.Errorf("invalid input %d", i)
		}
		if opened[i] == nil {
			t, err := j.e.openTree(ins[i], "")
			if err != nil {
				return nil, err
			}
			opened[i] = t
		}
		return opened[i].root, nil
	}

	// The input of an action is an input of the operation or the result of
	// an earlier action. Results are rebuilt for each use, which is once in
	// practice, so that trees are never shared between writers.
	type state struct {
		t    *tree
		snap *vfs.Snapshot
	}
	var results []*tree
	defer func() {
		for _, t := range results {
			t.close()
		}
	}()
	var apply func(i int) (state, error)
	input := func(i int64, before int) (state, error) {
		if n := int(i) - len(ins); n >= 0 {
			if n >= before {
				return state{}, fmt.Errorf("invalid action input %d", i)
			}
			return apply(n)
		}
		base := &ref{}
		if i >= 0 {
			base = ins[i]
		}
		t, err := j.e.openTree(base, "")
		if err != nil {
			return state{}, err
		}
		results = append(results, t)
		return state{t, vfs.TakeSnapshot(t.root)}, nil
	}
	apply = func(i int) (state, error) {
		a := f.Actions[i]
		st, err := input(a.Input, i)
		if err != nil {
			return st, err
		}
		root := st.t.root
		switch act := a.Action.(type) {
		case *pb.FileAction_Copy:
			var src *vfs.Inode
			if int(a.SecondaryInput) >= len(ins) {
				var s state
				if s, err = input(a.SecondaryInput, i); err == nil {
					src = s.t.root
				}
			} else {
				src, err = view(a.SecondaryInput)
			}
			if err != nil {
				return st, err
			}
			o, err := findOwner(act.Copy.Owner, view)
			if err != nil {
				return st, err
			}
			return st, j.e.doCopy(j.ctx, src, st.t, act.Copy, o)
		case *pb.FileAction_Mkdir:
			o, err := findOwner(act.Mkdir.Owner, view)
			if err != nil {
				return st, err
			}
			return st, doMkdir(root, act.Mkdir, o)
		case *pb.FileAction_Mkfile:
			o, err := findOwner(act.Mkfile.Owner, view)
			if err != nil {
				return st, err
			}
			return st, doMkfile(root, act.Mkfile, o)
		case *pb.FileAction_Symlink:
			o, err := findOwner(act.Symlink.Owner, view)
			if err != nil {
				return st, err
			}
			return st, doSymlink(root, act.Symlink, o)
		case *pb.FileAction_Rm:
			return st, doRm(root, act.Rm)
		}
		return st, fmt.Errorf("unsupported file action %T", a.Action)
	}

	var outs []*ref
	for i, a := range f.Actions {
		if a.Output < 0 {
			continue
		}
		st, err := apply(i)
		if err != nil {
			return nil, err
		}
		r, err := j.e.commit(st.t.base, st.snap, nil)
		if err != nil {
			return nil, err
		}
		for int(a.Output) >= len(outs) {
			outs = append(outs, nil)
		}
		outs[a.Output] = r
	}
	return outs, nil
}

// wrapSource adds the Dockerfile position of a failed vertex to err.
func wrapSource(err error, def *pb.Definition) error {
	var ve *errdefs.VertexError
	if def.GetSource() == nil || !errors.As(err, &ve) {
		return err
	}
	for _, loc := range def.Source.Locations[ve.Digest].GetLocations() {
		if i := int(loc.SourceIndex); i >= 0 && i < len(def.Source.Infos) {
			err = errdefs.WithSource(err, &errdefs.Source{Info: def.Source.Infos[i], Ranges: loc.Ranges})
		}
	}
	return err
}

func safeBase(p string) bool {
	return p != "" && p == path.Base(p) && p != "." && p != ".." && p != "/"
}
