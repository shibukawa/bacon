package bacontest

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Labels that bacontest puts on its containers.
const (
	// LabelTemplate is on templates and their copies: the template's name.
	LabelTemplate = "bacontest.template"
	// LabelKey is on templates: the key of what they were made from.
	LabelKey = "bacontest.key"
	// LabelFork is on copies made by Fork.
	LabelFork = "bacontest.fork"
)

// Template is a container that is started and prepared once, and then copied
// for each test with [Template.Fork]. A copy continues from the template's
// state: processes, memory, open files and files. So a database that took
// seconds to start and seed is ready for a test in tens of milliseconds, and
// each test has a database of its own.
//
// Declare templates as variables of the test package. The template is made
// when the first test forks it and is kept after the tests, also for the
// next run of the tests and for the tests of other packages: one with the
// same name and the same key (see [Template.Inputs]) is used again. Changing
// the image, the command, the environment, the inputs or Version makes a new
// one. [Prune] removes them.
type Template struct {
	// Name names the template, such as "pg-seeded". Letters, digits, "_",
	// "." and "-".
	Name string
	// Image is the image, such as "postgres:17-alpine". It is pulled if it
	// is not there.
	Image string
	// Entrypoint and Cmd replace those of the image if not nil.
	Entrypoint, Cmd []string
	// Env adds environment variables.
	Env map[string]string
	// Ports are the container ports, such as "5432" or "53/udp", that each
	// copy publishes on a free port of 127.0.0.1. See [Container.Addr].
	Ports []string
	// OnDisk keeps the writable layer of the container in files rather than
	// in memory. Copies of a template in memory are made faster.
	OnDisk bool
	// Wait tells when the program is ready. Without it, Setup runs at once.
	Wait Wait
	// Setup prepares the template once it is ready, such as by loading
	// data with Container.Exec or Container.CopyTo. It runs once for all
	// tests and runs of them, until the key changes.
	Setup func(ctx context.Context, c *Container) error
	// Inputs are files, such as "testdata/seed.sql", whose contents Setup
	// uses: a change makes a new template.
	Inputs []string
	// Version is part of the key. Change it when Setup changes.
	Version string
	// Timeout limits making the template; 5 minutes if 0.
	Timeout time.Duration

	dsn func(*Container) string // of the presets

	mu  sync.Mutex
	id  string // of the template, once it is ready
	err error  // why it could not be made; tried again by the next Fork
}

var validName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// Fork makes a running copy of the template for the test, making the
// template first if needed. The copy is removed when the test ends. Tests
// that fork the same template can run in parallel.
func (tp *Template) Fork(t testing.TB) *Container {
	t.Helper()
	c, err := tp.ForkContext(context.Background(), t.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := c.Remove(ctx); err != nil {
			t.Errorf("bacontest: removing %s: %v", c.Name, err)
		}
	})
	return c
}

// ForkContext is Fork for code outside of tests, such as TestMain or a
// benchmark harness. hint is put into the name of the copy. The caller
// removes the copy with [Container.Remove].
func (tp *Template) ForkContext(ctx context.Context, hint string) (*Container, error) {
	c, err := engine()
	if err != nil {
		return nil, err
	}
	id, err := tp.ensure(ctx, c)
	if err != nil {
		return nil, err
	}
	bindings := map[string]any{}
	for _, p := range tp.Ports {
		bindings[portKey(p)] = []map[string]string{{"HostIp": "127.0.0.1", "HostPort": "0"}}
	}
	name := "bacontest-" + tp.Name + "-" + sanitize(hint) + "-" + randomSuffix()
	var res struct {
		Id    string
		Name  string
		Ports []struct {
			IP          string
			PrivatePort int
			PublicPort  int
			Type        string
		}
	}
	body := map[string]any{
		"Labels":     map[string]string{LabelTemplate: tp.Name, LabelFork: "1"},
		"HostConfig": map[string]any{"PortBindings": bindings},
	}
	if err := c.do(ctx, "POST", "/containers/"+id+"/fork", url.Values{"name": {name}}, body, &res); err != nil {
		if isStatus(err, 404) || isStatus(err, 409) {
			// The template is gone or stopped (bacon serve ended, or
			// someone removed it): make it again next time.
			tp.mu.Lock()
			if tp.id == id {
				tp.id = ""
			}
			tp.mu.Unlock()
		}
		return nil, fmt.Errorf("bacontest: forking %s: %w", tp.Name, err)
	}
	ctr := &Container{ID: res.Id, Name: name, c: c, host: "127.0.0.1", ports: map[string]int{}, dsn: tp.dsn}
	for _, p := range res.Ports {
		if p.PublicPort != 0 {
			ctr.ports[strconv.Itoa(p.PrivatePort)+"/"+p.Type] = p.PublicPort
			if p.IP != "" && p.IP != "0.0.0.0" {
				ctr.host = p.IP
			}
		}
	}
	if err := ctr.waitPorts(ctx, tp.Ports); err != nil {
		ctr.Remove(context.Background())
		return nil, err
	}
	return ctr, nil
}

// waitPorts waits until bacon knows the host port of each published port.
// It does when the program listens, which in a copy is at once.
func (c *Container) waitPorts(ctx context.Context, ports []string) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		missing := slices.ContainsFunc(ports, func(p string) bool { return c.Port(p) == 0 })
		if !missing {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("bacontest: %s: no host port for %v; does the program listen on it?", c.Name, ports)
		}
		var info struct {
			NetworkSettings struct {
				Ports map[string][]struct{ HostIp, HostPort string }
			}
		}
		if err := c.c.do(ctx, "GET", "/containers/"+c.ID+"/json", nil, nil, &info); err != nil {
			return err
		}
		for k, binds := range info.NetworkSettings.Ports {
			for _, b := range binds {
				if n, _ := strconv.Atoi(b.HostPort); n != 0 {
					c.ports[k] = n
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Remove stops and removes the container.
func (c *Container) Remove(ctx context.Context) error {
	err := c.c.do(ctx, "DELETE", "/containers/"+c.ID, url.Values{"force": {"1"}, "v": {"1"}}, nil, nil)
	if isStatus(err, 404) {
		return nil
	}
	return err
}

// ensure returns the ID of the ready template, making it if needed.
func (tp *Template) ensure(ctx context.Context, c *client) (string, error) {
	tp.mu.Lock()
	defer tp.mu.Unlock()
	if tp.id != "" {
		return tp.id, nil
	}
	if !validName.MatchString(tp.Name) {
		return "", fmt.Errorf("bacontest: template name %q: use letters, digits, _, . and -", tp.Name)
	}
	timeout := tp.Timeout
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	id, err := tp.make(ctx, c)
	if err != nil {
		return "", fmt.Errorf("bacontest: template %s: %w", tp.Name, err)
	}
	tp.id = id
	return id, nil
}

// make finds or makes the template. Several test processes (go test runs
// the packages in parallel) may want the same one: the first creates it
// under a name of its own and renames it when it is ready; the others wait
// for that name.
func (tp *Template) make(ctx context.Context, c *client) (string, error) {
	imageID, err := c.pull(ctx, tp.Image)
	if err != nil {
		return "", err
	}
	key, err := tp.key(imageID)
	if err != nil {
		return "", err
	}
	ready := "bacontest-" + tp.Name + "-" + key[:12]
	making := ready + "-making"
	for {
		if id, running, err := c.state(ctx, ready); err != nil {
			return "", err
		} else if id != "" {
			if running {
				return id, nil
			}
			// Stopped, as when bacon serve ended: the state is gone.
			if err := c.remove(ctx, id); err != nil {
				return "", err
			}
		}
		id, err := tp.create(ctx, c, making, key)
		if isStatus(err, 409) {
			// Another process makes it. If that one died, its container
			// is left behind stopped or too old: take over.
			var info struct {
				Created string
				State   struct{ Running bool }
			}
			if err := c.do(ctx, "GET", "/containers/"+making+"/json", nil, nil, &info); err == nil {
				created, _ := time.Parse(time.RFC3339Nano, info.Created)
				if !info.State.Running && time.Since(created) > 10*time.Second || time.Since(created) > tp.timeout() {
					c.remove(ctx, making)
					continue
				}
			}
			select {
			case <-ctx.Done():
				return "", fmt.Errorf("waiting for another test process to make it: %w", ctx.Err())
			case <-time.After(250 * time.Millisecond):
			}
			continue
		}
		if err != nil {
			return "", err
		}
		// The process that made it may have finished between the look for
		// the ready one above and this create, freeing the name.
		if rid, running, err := c.state(ctx, ready); err == nil && rid != "" && running {
			c.remove(context.Background(), id)
			return rid, nil
		}
		if err := tp.prepare(ctx, c, id); err != nil {
			c.remove(context.Background(), id)
			return "", err
		}
		if err := c.do(ctx, "POST", "/containers/"+id+"/rename", url.Values{"name": {ready}}, nil, nil); err != nil {
			c.remove(context.Background(), id)
			if isStatus(err, 409) {
				continue // made by another process after all: use that one
			}
			return "", err
		}
		tp.removeOld(ctx, c, key)
		return id, nil
	}
}

func (tp *Template) timeout() time.Duration {
	if tp.Timeout == 0 {
		return 5 * time.Minute
	}
	return tp.Timeout
}

// create creates and starts the container of the template.
func (tp *Template) create(ctx context.Context, c *client, name, key string) (string, error) {
	labels := map[string]string{LabelTemplate: tp.Name, LabelKey: key}
	if !tp.OnDisk {
		labels["bacon.memfs"] = "1"
	}
	cfg := map[string]any{"Image": tp.Image, "Env": tp.env(), "Labels": labels}
	if tp.Entrypoint != nil {
		cfg["Entrypoint"] = tp.Entrypoint
	}
	if tp.Cmd != nil {
		cfg["Cmd"] = tp.Cmd
	}
	if len(tp.Ports) > 0 {
		exposed := map[string]struct{}{}
		for _, p := range tp.Ports {
			exposed[portKey(p)] = struct{}{}
		}
		cfg["ExposedPorts"] = exposed
	}
	var res struct{ Id string }
	if err := c.do(ctx, "POST", "/containers/create", url.Values{"name": {name}}, cfg, &res); err != nil {
		return "", err
	}
	if err := c.do(ctx, "POST", "/containers/"+res.Id+"/start", nil, nil, nil); err != nil {
		c.remove(context.Background(), res.Id)
		return "", err
	}
	return res.Id, nil
}

// prepare waits for the template's program and runs Setup.
func (tp *Template) prepare(ctx context.Context, c *client, id string) error {
	ctr := &Container{ID: id, Name: tp.Name, c: c, host: "127.0.0.1", ports: map[string]int{}}
	if tp.Wait != nil {
		if err := tp.Wait.wait(ctx, ctr); err != nil {
			return withLogs(ctx, ctr, err)
		}
	}
	if tp.Setup != nil {
		if err := tp.Setup(ctx, ctr); err != nil {
			return withLogs(ctx, ctr, fmt.Errorf("setup: %w", err))
		}
	}
	var info struct{ State struct{ Running bool } }
	if err := c.do(ctx, "GET", "/containers/"+id+"/json", nil, nil, &info); err != nil {
		return err
	}
	if !info.State.Running {
		return withLogs(ctx, ctr, errors.New("the container stopped"))
	}
	return nil
}

// withLogs adds the end of the container's output to err.
func withLogs(ctx context.Context, c *Container, err error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	out, _ := c.Logs(ctx)
	if len(out) > 4000 {
		out = "…" + out[len(out)-4000:]
	}
	if out == "" {
		return err
	}
	return fmt.Errorf("%w\noutput of the container:\n%s", err, out)
}

// removeOld removes the templates of the same name made from other inputs.
func (tp *Template) removeOld(ctx context.Context, c *client, key string) {
	filters, _ := json.Marshal(map[string][]string{"label": {LabelTemplate + "=" + tp.Name, LabelKey}})
	var list []struct {
		Id     string
		Labels map[string]string
	}
	if c.do(ctx, "GET", "/containers/json", url.Values{"all": {"1"}, "filters": {string(filters)}}, nil, &list) != nil {
		return
	}
	for _, x := range list {
		if x.Labels[LabelKey] != key && x.Labels[LabelFork] == "" {
			c.remove(ctx, x.Id)
		}
	}
}

func (tp *Template) env() []string {
	var env []string
	for k, v := range tp.Env {
		env = append(env, k+"="+v)
	}
	sort.Strings(env)
	return env
}

// key is a hash of what the template is made from.
func (tp *Template) key(imageID string) (string, error) {
	h := sha256.New()
	w := func(v any) {
		b, _ := json.Marshal(v)
		h.Write(b)
		h.Write([]byte{0})
	}
	w([]any{1, tp.Name, tp.Image, imageID, tp.Entrypoint, tp.Cmd, tp.env(), tp.OnDisk, tp.Version})
	for _, f := range tp.Inputs {
		b, err := os.ReadFile(f)
		if err != nil {
			return "", fmt.Errorf("input: %w", err)
		}
		w(f)
		w(sha256.Sum256(b))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// state returns the ID of the container named name and whether it runs, or
// "" if there is none.
func (c *client) state(ctx context.Context, name string) (string, bool, error) {
	var info struct {
		Id    string
		State struct{ Running bool }
	}
	err := c.do(ctx, "GET", "/containers/"+name+"/json", nil, nil, &info)
	if isStatus(err, 404) {
		return "", false, nil
	}
	return info.Id, info.State.Running, err
}

func (c *client) remove(ctx context.Context, id string) error {
	err := c.do(ctx, "DELETE", "/containers/"+id, url.Values{"force": {"1"}, "v": {"1"}}, nil, nil)
	if isStatus(err, 404) {
		return nil
	}
	return err
}

// pull returns the ID of the image, pulling it if it is not there.
func (c *client) pull(ctx context.Context, ref string) (string, error) {
	var info struct{ Id string }
	err := c.do(ctx, "GET", "/images/"+ref+"/json", nil, nil, &info)
	if err == nil {
		return info.Id, nil
	}
	if !isStatus(err, 404) {
		return "", err
	}
	res, err := c.send(ctx, "POST", "/images/create", url.Values{"fromImage": {ref}}, nil)
	if err != nil {
		return "", fmt.Errorf("pull %s: %w", ref, err)
	}
	// The progress ends with an error message if the pull failed.
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var m struct{ Error string }
		if json.Unmarshal(sc.Bytes(), &m) == nil && m.Error != "" {
			res.Body.Close()
			return "", fmt.Errorf("pull %s: %s", ref, m.Error)
		}
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	if err := c.do(ctx, "GET", "/images/"+ref+"/json", nil, nil, &info); err != nil {
		return "", fmt.Errorf("pull %s: %w", ref, err)
	}
	return info.Id, nil
}

// Prune removes the templates and the copies that bacontest left, such as
// the copies of tests that were killed. It does not wait for running tests.
func Prune(ctx context.Context) error {
	c, err := engine()
	if err != nil {
		return err
	}
	filters, _ := json.Marshal(map[string][]string{"label": {LabelTemplate}})
	var list []struct{ Id string }
	if err := c.do(ctx, "GET", "/containers/json", url.Values{"all": {"1"}, "filters": {string(filters)}}, nil, &list); err != nil {
		return err
	}
	var errs []error
	for _, x := range list {
		errs = append(errs, c.remove(ctx, x.Id))
	}
	return errors.Join(errs...)
}

var unsafeChars = regexp.MustCompile(`[^a-zA-Z0-9_.-]+`)

// sanitize makes s usable in a container name.
func sanitize(s string) string {
	s = strings.Trim(unsafeChars.ReplaceAllString(s, "_"), "_.-")
	if len(s) > 40 {
		s = s[:40]
	}
	if s == "" {
		s = "x"
	}
	return s
}

func randomSuffix() string {
	var b [4]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
