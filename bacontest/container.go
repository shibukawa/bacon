package bacontest

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// Container is a running container: a copy of a [Template] made by
// [Template.Fork], or the template itself while [Template.Setup] runs.
type Container struct {
	ID   string
	Name string
	c    *client
	// ports has the host ports by container port ("5432/tcp").
	ports map[string]int
	host  string
	dsn   func(*Container) string
}

// DSN returns the address for clients of a copy of a preset template, such
// as postgres://... for [Postgres]; it is empty for other templates.
func (c *Container) DSN() string {
	if c.dsn == nil {
		return ""
	}
	return c.dsn(c)
}

// Host returns the address on which the published ports listen.
func (c *Container) Host() string { return c.host }

// Port returns the host port of a published container port, like "5432" or
// "5432/tcp", or 0 if it is not published.
func (c *Container) Port(port string) int { return c.ports[portKey(port)] }

// Addr returns HOST:PORT for a published container port, for clients on this
// machine. It is empty if the port is not published.
func (c *Container) Addr(port string) string {
	p := c.Port(port)
	if p == 0 {
		return ""
	}
	return net.JoinHostPort(c.host, strconv.Itoa(p))
}

func portKey(port string) string {
	if !strings.Contains(port, "/") {
		return port + "/tcp"
	}
	return port
}

// ExecResult is how a command in a container ended and what it wrote.
type ExecResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

// Exec runs a command in the container and waits for it. An error means that
// it could not run; a command that fails has an ExitCode other than 0.
func (c *Container) Exec(ctx context.Context, cmd ...string) (ExecResult, error) {
	var created struct{ Id string }
	err := c.c.do(ctx, "POST", "/containers/"+c.ID+"/exec", nil, map[string]any{
		"Cmd": cmd, "AttachStdout": true, "AttachStderr": true,
	}, &created)
	if err != nil {
		return ExecResult{}, fmt.Errorf("exec %q: %w", cmd, err)
	}
	res, err := c.c.send(ctx, "POST", "/exec/"+created.Id+"/start", nil, map[string]any{"Detach": false, "Tty": false})
	if err != nil {
		return ExecResult{}, fmt.Errorf("exec %q: %w", cmd, err)
	}
	var stdout, stderr bytes.Buffer
	err = demux(res.Body, &stdout, &stderr)
	res.Body.Close()
	if err != nil {
		return ExecResult{}, fmt.Errorf("exec %q: %w", cmd, err)
	}
	r := ExecResult{Stdout: stdout.String(), Stderr: stderr.String()}
	// The output ends with the process; its exit code may follow shortly.
	for {
		var st struct {
			Running  bool
			ExitCode int
		}
		if err := c.c.do(ctx, "GET", "/exec/"+created.Id+"/json", nil, nil, &st); err != nil {
			return r, fmt.Errorf("exec %q: %w", cmd, err)
		}
		if !st.Running {
			r.ExitCode = st.ExitCode
			return r, nil
		}
		select {
		case <-ctx.Done():
			return r, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// MustExec runs a command like [Container.Exec] and returns its standard
// output; it fails if the command cannot run or ends with an exit code other
// than 0.
func (c *Container) MustExec(ctx context.Context, cmd ...string) (string, error) {
	r, err := c.Exec(ctx, cmd...)
	if err != nil {
		return "", err
	}
	if r.ExitCode != 0 {
		return r.Stdout, fmt.Errorf("%q ended with exit code %d: %s", cmd, r.ExitCode, strings.TrimSpace(r.Stderr))
	}
	return r.Stdout, nil
}

// CopyTo writes a file into the container, creating it with mode (like
// 0o644). The directory must exist.
func (c *Container) CopyTo(ctx context.Context, file string, content []byte, mode int64) error {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: path.Base(file), Mode: mode, Size: int64(len(content)), ModTime: time.Now()}); err != nil {
		return err
	}
	tw.Write(content)
	if err := tw.Close(); err != nil {
		return err
	}
	q := url.Values{"path": {path.Dir(file)}}
	if err := c.c.do(ctx, "PUT", "/containers/"+c.ID+"/archive", q, &b, nil); err != nil {
		return fmt.Errorf("copy to %s: %w", file, err)
	}
	return nil
}

// Logs returns what the container's program has written so far.
func (c *Container) Logs(ctx context.Context) (string, error) {
	res, err := c.c.send(ctx, "GET", "/containers/"+c.ID+"/logs", url.Values{"stdout": {"1"}, "stderr": {"1"}}, nil)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var out bytes.Buffer
	err = demux(res.Body, &out, &out)
	return out.String(), err
}

// followLogs streams the output of the container to w until ctx ends or the
// container stops.
func (c *Container) followLogs(ctx context.Context, w io.Writer) error {
	res, err := c.c.send(ctx, "GET", "/containers/"+c.ID+"/logs", url.Values{"stdout": {"1"}, "stderr": {"1"}, "follow": {"1"}}, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	return demux(res.Body, w, w)
}
