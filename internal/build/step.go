package build

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/hostos"

	gwpb "github.com/moby/buildkit/frontend/gateway/pb"
	"github.com/moby/buildkit/session/secrets"
	"github.com/moby/buildkit/solver/pb"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/procname"
)

// Each RUN step has a process of its own. Windows lets a process map guest
// memory for only one partition at a time (WHvMapGpaRange fails with
// ERROR_VID_PARTITION_ALREADY_EXISTS for the second one), so stages could not
// be built in parallel, nor anything while the daemon runs a container.
//
// The child reads a stepRequest from stdin and writes stepMessages to
// stdout, one JSON value per line. Closing its stdin cancels the step, which
// also happens when the parent dies.

type stepRequest struct {
	Root    string // image store
	ID      string // container ID
	Op      []byte // pb.ExecOp
	Inputs  [][]string
	Secrets map[string][]byte
	Trace   bool
}

type stepMessage struct {
	Stream int64  `json:",omitempty"` // with Data: output of the command
	Data   []byte `json:",omitempty"`

	Done     bool        `json:",omitempty"`
	Outputs  []*[]string `json:",omitempty"`
	ExitCode *uint32     `json:",omitempty"` // of a command that failed
	Error    string      `json:",omitempty"`
}

// exec runs a command in a child process.
func (j *job) exec(op *pb.ExecOp, ins []*ref, t *task) ([]*ref, error) {
	req := stepRequest{Root: j.e.Store.Root, ID: "build-" + newID(), Secrets: map[string][]byte{}, Trace: j.e.Trace != nil}
	var err error
	if req.Op, err = op.MarshalVT(); err != nil {
		return nil, err
	}
	for _, in := range ins {
		req.Inputs = append(req.Inputs, in.layers)
	}
	secret := func(id string, optional bool) error {
		b, err := j.secret(id)
		if err == nil {
			req.Secrets[id] = b
		} else if optional && errors.Is(err, secrets.ErrNotFound) {
			err = nil
		}
		return err
	}
	for _, s := range op.Secretenv {
		if err := secret(s.ID, s.Optional); err != nil {
			return nil, err
		}
	}
	for _, m := range op.Mounts {
		if s := m.SecretOpt; m.MountType == pb.MountType_SECRET && s != nil {
			if err := secret(s.ID, s.Optional); err != nil {
				return nil, err
			}
		}
	}
	input, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	select {
	case j.e.execSem <- struct{}{}:
	case <-j.ctx.Done():
		return nil, context.Cause(j.ctx)
	}
	defer func() { <-j.e.execSem }()

	argv := j.e.StepCommand
	if len(argv) == 0 {
		exe, err := procname.Exe(j.e.Store.Root, "build")
		if err != nil {
			return nil, err
		}
		argv = []string{exe, "build-step"}
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	// Ctrl+C in a console must reach only the parent.
	hostos.Detach(cmd)
	tail := &hostos.TailWriter{W: j.e.Trace}
	cmd.Stderr = tail
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start build step: %w", err)
	}
	// The child may not remove its directories (package lockdown).
	defer container.RemoveDirs(j.e.Store.Root, req.ID)
	defer os.RemoveAll(layerOutDir(j.e.Store.Root, req.ID))
	exited := make(chan struct{})
	stop := context.AfterFunc(j.ctx, func() {
		stdin.Close()
		select {
		case <-exited:
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
		}
	})
	defer stop()
	stdin.Write(append(input, '\n')) // on errors the child fails, too

	var res stepMessage
	var readErr error
	dec := json.NewDecoder(stdout)
	for !res.Done {
		var m stepMessage
		if readErr = dec.Decode(&m); readErr != nil {
			break
		}
		if m.Stream != 0 {
			t.log(m.Stream, m.Data)
			continue
		}
		res = m
	}
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		cmd.Process.Kill() // it would block writing to us
	}
	stdin.Close()
	waitErr := cmd.Wait()
	close(exited)
	if j.ctx.Err() != nil {
		return nil, context.Cause(j.ctx)
	}
	switch {
	case !res.Done:
		return nil, fmt.Errorf("the process of the build step failed: %v: %s", waitErr, tail)
	case res.ExitCode != nil:
		return nil, fmt.Errorf("process %q did not complete successfully: %w", strings.Join(op.Meta.Args, " "), &gwpb.ExitError{ExitCode: *res.ExitCode})
	case res.Error != "":
		return nil, errors.New(res.Error)
	}
	// The child is not trusted: its outputs may have the layers of its
	// inputs, and those that it made, which go into the store only if
	// their contents are what their names say.
	known := map[string]bool{}
	for _, in := range ins {
		for _, d := range in.layers {
			known[d] = true
		}
	}
	outs := make([]*ref, len(res.Outputs))
	for i, o := range res.Outputs {
		if o == nil {
			continue
		}
		for _, d := range *o {
			if known[d] {
				continue
			}
			if err := j.e.Store.TakeLayer(layerOutDir(j.e.Store.Root, req.ID), d); err != nil {
				return nil, fmt.Errorf("build step: %w", err)
			}
			known[d] = true
		}
		outs[i] = &ref{layers: *o}
	}
	return outs, nil
}

// layerOutDir is where the build step of container id puts its layers.
func layerOutDir(root, id string) string {
	return filepath.Join(root, "containers", id+"-layers")
}

// ServeStep is the child process of a RUN step. It returns the exit code.
func ServeStep() int {
	out := &messageWriter{w: os.Stdout}
	os.Stdout = os.Stderr // keep stray output away from the messages
	stdin := bufio.NewReader(os.Stdin)
	line, err := stdin.ReadBytes('\n')
	if err != nil {
		fmt.Fprintln(os.Stderr, "bacon: this command is used internally by builds")
		return 2
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	go func() {
		io.Copy(io.Discard, stdin)
		cancel(context.Canceled)
	}()
	res := stepMessage{Done: true}
	outs, err := serveStep(ctx, line, out)
	var exit *gwpb.ExitError
	switch {
	case errors.As(err, &exit):
		res.ExitCode = &exit.ExitCode
	case err != nil:
		res.Error = err.Error()
	}
	for _, o := range outs {
		if o == nil {
			res.Outputs = append(res.Outputs, nil)
			continue
		}
		ls := append([]string{}, o.layers...)
		res.Outputs = append(res.Outputs, &ls)
	}
	if out.send(res) != nil {
		return 1
	}
	return 0
}

func serveStep(ctx context.Context, line []byte, out *messageWriter) ([]*ref, error) {
	var req stepRequest
	if err := json.Unmarshal(line, &req); err != nil {
		return nil, err
	}
	store, err := image.Open(req.Root)
	if err != nil {
		return nil, err
	}
	e := &Engine{Store: store, layerOut: layerOutDir(store.Root, req.ID)}
	if req.Trace {
		e.Trace = os.Stderr
	}
	s := &step{e: e, ctx: ctx, id: req.ID, op: &pb.ExecOp{}, secrets: req.Secrets, out: func(stream int64) io.Writer {
		return streamWriter{out, stream}
	}}
	if err := s.op.UnmarshalVT(req.Op); err != nil {
		return nil, err
	}
	// The step may write only its own directories, its cache mounts and
	// where its layers go (package lockdown).
	write := []string{e.layerOut}
	for _, m := range s.op.Mounts {
		if m.MountType == pb.MountType_CACHE {
			write = append(write, e.mountDir(cacheID(m)))
		}
	}
	for _, d := range write {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	if err := container.Confine(store, req.ID, nil, write, container.Uses{}); err != nil {
		return nil, err
	}
	for _, ls := range req.Inputs {
		s.ins = append(s.ins, &ref{layers: ls})
	}
	return s.run()
}

type messageWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (m *messageWriter) send(v stepMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return json.NewEncoder(m.w).Encode(v)
}

type streamWriter struct {
	m      *messageWriter
	stream int64
}

func (s streamWriter) Write(p []byte) (int, error) {
	if err := s.m.send(stepMessage{Stream: s.stream, Data: p}); err != nil {
		return 0, err
	}
	return len(p), nil
}
