package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/apisock"
	"github.com/shibukawa/bacon/internal/hostos"
)

// engineInfo is serve.json in BACON_HOME: where the running bacon serve
// takes requests, for the other commands.
type engineInfo struct {
	Host    string // like DOCKER_HOST
	Version string
	Commit  string
	PID     int
}

func engineFile(root string) string { return filepath.Join(root, "serve.json") }

// writeEngine records that this bacon serve takes requests on host.
func writeEngine(root, host string) error {
	b, _ := json.Marshal(engineInfo{Host: host, Version: api.Version, Commit: api.Commit(), PID: os.Getpid()})
	return hostos.WritePrivate(engineFile(root), b)
}

// removeEngine removes serve.json if this process wrote it.
func removeEngine(root string) {
	if i, err := readEngine(root); err == nil && i.PID == os.Getpid() {
		os.Remove(engineFile(root))
	}
}

func readEngine(root string) (engineInfo, error) {
	var i engineInfo
	b, err := os.ReadFile(engineFile(root))
	if err != nil {
		return i, err
	}
	if err := json.Unmarshal(b, &i); err != nil {
		return i, fmt.Errorf("%s: %w", engineFile(root), err)
	}
	if i.Host == "" {
		return i, fmt.Errorf("%s: no address", engineFile(root))
	}
	return i, nil
}

// engine is a client of the Engine API of bacon serve.
type engine struct {
	engineInfo
	http http.Client
}

func newEngine(i engineInfo) *engine {
	return &engine{engineInfo: i, http: http.Client{Transport: apisock.Transport(i.Host)}}
}

// runningEngine returns the bacon serve of root, or nil if none runs.
func runningEngine(root string) *engine {
	i, err := readEngine(root)
	if err != nil {
		return nil
	}
	e := newEngine(i)
	if !e.ping() {
		return nil
	}
	return e
}

func (e *engine) ping() bool {
	c := http.Client{Transport: e.http.Transport, Timeout: 3 * time.Second}
	res, err := c.Get("http://docker/_ping")
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode == 200
}

// sameVersion reports whether bacon serve is this program in this version.
func (e *engine) sameVersion() bool {
	return e.Version == api.Version && e.Commit == api.Commit()
}

// idleTimeout is how long a bacon serve that startEngine started waits for
// use before it ends.
const idleTimeout = time.Minute

// startEngine returns the running bacon serve of root, or starts one in the
// background. That one writes to serve.log in root and ends when nothing has
// used it for a while. A bacon serve of another version is replaced when it
// has no running containers.
func startEngine(root string) (*engine, error) { return launchEngine(root, idleTimeout) }

// launchEngine is startEngine; the bacon serve it starts ends after idle
// without use, or never if idle is 0.
func launchEngine(root string, idle time.Duration) (*engine, error) {
	if e := runningEngine(root); e != nil {
		if e.sameVersion() {
			return e, nil
		}
		var running []any
		if err := e.do("GET", "/containers/json", nil, &running); err != nil || len(running) > 0 {
			fmt.Fprintf(os.Stderr, "bacon: the running bacon serve is %s (%s), this is %s (%s); restart it with \"bacon serve stop\" when its containers are done\n",
				e.Version, e.Commit, api.Version, api.Commit())
			return e, nil
		}
		if err := e.shutdown(); err != nil {
			return nil, err
		}
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	logPath := filepath.Join(root, "serve.log")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	args := []string{"serve"}
	if idle > 0 {
		args = append(args, "--idle", idle.String())
		fmt.Fprintf(log, "\n%s: started on demand\n", time.Now().Format(time.DateTime))
	} else {
		fmt.Fprintf(log, "\n%s: started\n", time.Now().Format(time.DateTime))
	}
	cmd := exec.Command(self, args...)
	cmd.Args[0] = "bacon" // not docker, if that is how this was called
	cmd.Stdout, cmd.Stderr = log, log
	hostos.Background(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		if e := runningEngine(root); e != nil {
			return e, nil
		}
		select {
		case <-exited:
			// Another one may have been started at the same time.
			if e := runningEngine(root); e != nil {
				return e, nil
			}
			return nil, fmt.Errorf("bacon serve ended; see %s", logPath)
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil, fmt.Errorf("bacon serve did not start; see %s", logPath)
}

// mustEngine is startEngine for commands, which end on errors.
func mustEngine() *engine {
	e, err := startEngine(openStore().Root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bacon: cannot start bacon serve:", err)
		os.Exit(1)
	}
	return e
}

// shutdown stops the containers of bacon serve and ends it.
func (e *engine) shutdown() error {
	if err := e.do("POST", "/bacon/shutdown", nil, nil); err != nil {
		return err
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if !e.ping() {
			return nil
		}
	}
	return errors.New("bacon serve did not end")
}

// do sends a request with a JSON body, if in is not nil, and decodes the
// response into out, if not nil.
func (e *engine) do(method, path string, in, out any) error {
	res, err := e.request(method, path, in)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if out == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

// request is do for responses that are streams. The caller closes the body.
func (e *engine) request(method, path string, in any) (*http.Response, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, "http://docker"+path, body)
	if err != nil {
		return nil, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := e.http.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 300 {
		defer res.Body.Close()
		var a struct {
			Message string `json:"message"`
		}
		b, _ := io.ReadAll(res.Body)
		if json.Unmarshal(b, &a) != nil || a.Message == "" {
			a.Message = res.Status
		}
		return nil, &httpError{res.StatusCode, a.Message}
	}
	return res, nil
}

type httpError struct {
	code int
	msg  string
}

func (e *httpError) Error() string { return e.msg }
