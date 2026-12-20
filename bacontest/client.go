package bacontest

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// client talks to the Engine API of bacon serve.
type client struct {
	host string // like DOCKER_HOST
	base string // URL of the API, without a trailing slash
	http *http.Client
}

var (
	defaultOnce   sync.Once
	defaultClient *client
	defaultErr    error
	testEngine    *client // replaces the default in tests
)

// engine returns the client of the bacon serve that the tests use, see
// [Available].
func engine() (*client, error) {
	if testEngine != nil {
		return testEngine, nil
	}
	defaultOnce.Do(func() { defaultClient, defaultErr = findEngine() })
	return defaultClient, defaultErr
}

// Available reports why the tests cannot use bacon serve, or nil if they can.
// Use it to skip tests where bacon is not installed:
//
//	if err := bacontest.Available(); err != nil {
//		t.Skip(err)
//	}
func Available() error {
	_, err := engine()
	return err
}

// findEngine looks for bacon serve: at BACON_HOST, at DOCKER_HOST, at the
// address that a running bacon serve recorded in serve.json in BACON_HOME,
// and else it starts one with the bacon command.
func findEngine() (*client, error) {
	for _, env := range []string{"BACON_HOST", "DOCKER_HOST"} {
		if h := os.Getenv(env); h != "" {
			c, err := newClient(h)
			if err == nil {
				err = c.checkBacon(context.Background())
			}
			if err != nil {
				return nil, fmt.Errorf("bacontest: %s=%s: %w", env, h, err)
			}
			return c, nil
		}
	}
	root := baconHome()
	if c, err := servedAt(root); err == nil {
		return c, nil
	}
	// Commands of bacon start bacon serve in the background when none runs.
	exe, err := exec.LookPath("bacon")
	if err != nil {
		return nil, errors.New("bacontest: bacon serve does not run and the bacon command is not on PATH")
	}
	if out, err := exec.Command(exe, "ps", "-q").CombinedOutput(); err != nil {
		return nil, fmt.Errorf("bacontest: bacon ps: %v: %s", err, bytes.TrimSpace(out))
	}
	c, err := servedAt(root)
	if err != nil {
		return nil, fmt.Errorf("bacontest: bacon serve was started but cannot be used: %w", err)
	}
	return c, nil
}

func baconHome() string {
	if v := os.Getenv("BACON_HOME"); v != "" {
		return v
	}
	// As image.DefaultRoot: ~/.bacon of older versions if it is there,
	// else the system's directory of programs' data.
	home, _ := os.UserHomeDir()
	old := filepath.Join(home, ".bacon")
	if fi, err := os.Stat(old); err == nil && fi.IsDir() {
		return old
	}
	var d string
	switch runtime.GOOS {
	case "windows":
		d = os.Getenv("LOCALAPPDATA")
	case "darwin":
		d = filepath.Join(home, "Library", "Application Support")
	default:
		if d = os.Getenv("XDG_DATA_HOME"); !filepath.IsAbs(d) {
			d = filepath.Join(home, ".local", "share")
		}
	}
	if !filepath.IsAbs(d) {
		return old
	}
	return filepath.Join(d, "bacon")
}

// servedAt returns the client of the bacon serve that runs for root.
func servedAt(root string) (*client, error) {
	b, err := os.ReadFile(filepath.Join(root, "serve.json"))
	if err != nil {
		return nil, err
	}
	var info struct{ Host string }
	if err := json.Unmarshal(b, &info); err != nil {
		return nil, err
	}
	c, err := newClient(info.Host)
	if err != nil {
		return nil, err
	}
	return c, c.checkBacon(context.Background())
}

func newClient(host string) (*client, error) {
	proto, addr, ok := strings.Cut(host, "://")
	if !ok {
		return nil, fmt.Errorf("%q is not an address of the Engine API", host)
	}
	c := &client{host: host, base: "http://docker"}
	var dial func(ctx context.Context) (net.Conn, error)
	switch proto {
	case "tcp":
		c.base = "http://" + addr
		dial = func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr)
		}
	case "unix":
		dial = func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", addr)
		}
	case "npipe":
		dial = func(ctx context.Context) (net.Conn, error) { return dialPipe(ctx, addr) }
	default:
		return nil, fmt.Errorf("%q: unknown protocol %s", host, proto)
	}
	c.http = &http.Client{Transport: &http.Transport{
		DialContext:     func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
		IdleConnTimeout: 30 * time.Second,
	}}
	return c, nil
}

// checkBacon makes sure that the API is bacon's: only bacon can fork.
func (c *client) checkBacon(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", c.base+"/_ping", nil)
	if err != nil {
		return err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	if s := res.Header.Get("Server"); !strings.HasPrefix(s, "bacon/") {
		return fmt.Errorf("the Engine API is not bacon serve (Server: %q); bacontest needs bacon to fork containers", s)
	}
	return nil
}

// apiError is an error answer of the API.
type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string { return fmt.Sprintf("%d: %s", e.Status, e.Message) }

func isStatus(err error, status int) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == status
}

// do sends a request with a JSON body (if in is not nil) and decodes a JSON
// answer into out (if not nil).
func (c *client) do(ctx context.Context, method, path string, query url.Values, in, out any) error {
	res, err := c.send(ctx, method, path, query, in)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if out == nil {
		io.Copy(io.Discard, res.Body)
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

// send sends a request and returns the answer if it is not an error.
func (c *client) send(ctx context.Context, method, path string, query url.Values, in any) (*http.Response, error) {
	var body io.Reader
	ctype := ""
	switch v := in.(type) {
	case nil:
	case io.Reader:
		body, ctype = v, "application/x-tar"
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		body, ctype = bytes.NewReader(b), "application/json"
	}
	u := c.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 400 {
		defer res.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		var m struct{ Message string }
		if json.Unmarshal(b, &m) != nil || m.Message == "" {
			m.Message = strings.TrimSpace(string(b))
		}
		return nil, &apiError{res.StatusCode, m.Message}
	}
	return res, nil
}

// demux copies a multiplexed stream of the API (output of a container
// without a terminal) to stdout and stderr.
func demux(r io.Reader, stdout, stderr io.Writer) error {
	var h [8]byte
	for {
		if _, err := io.ReadFull(r, h[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		w := stdout
		if h[0] == 2 {
			w = stderr
		}
		if _, err := io.CopyN(w, r, int64(binary.BigEndian.Uint32(h[4:]))); err != nil {
			return err
		}
	}
}
