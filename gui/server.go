package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/shibukawa/bacon/internal/apisock"
	"github.com/shibukawa/bacon/internal/brewpath"
)

// The app does what bacon does from a terminal: it runs the bacon command
// for bacon serve (start, the address of the monitor, stop) and talks to the
// Engine API only to watch it.

// findBacon returns the bacon command: beside the app (Windows, and builds
// next to each other), where Homebrew or the macOS package puts it, or on PATH.
func findBacon() (string, error) {
	name := "bacon"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	var dirs []string
	if self, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(self); err == nil {
			self = real
		}
		self = brewpath.Stable(self) // brew upgrade may remove the version that runs
		dirs = append(dirs, filepath.Dir(self))
		if runtime.GOOS == "darwin" {
			// Homebrew: bacon.app/Contents/MacOS and libexec/bin.
			dirs = append(dirs, filepath.Join(filepath.Dir(self), "..", "..", "..", "libexec", "bin"))
		}
	}
	if runtime.GOOS == "darwin" {
		dirs = append(dirs, "/usr/local/bacon/bin")
	}
	for _, d := range dirs {
		p := filepath.Join(d, name)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
			return p, nil
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	return "", errors.New("the bacon command is not installed")
}

// bacon runs the bacon command and returns what it printed.
func bacon(exe string, args ...string) (string, error) {
	cmd := exec.Command(exe, args...)
	hideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return "", errors.New(strings.TrimSpace(string(ee.Stderr)))
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// home is BACON_HOME.
func home() string {
	if h := os.Getenv("BACON_HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".bacon")
}

// engine is the Engine API of the running bacon serve.
type engine struct {
	host string
	http http.Client
}

// connect reads serve.json, where bacon serve says where it listens.
func connect() (*engine, error) {
	b, err := os.ReadFile(filepath.Join(home(), "serve.json"))
	if err != nil {
		return nil, err
	}
	var info struct{ Host string }
	if err := json.Unmarshal(b, &info); err != nil || info.Host == "" {
		return nil, fmt.Errorf("serve.json: %v", err)
	}
	return &engine{host: info.Host, http: http.Client{Transport: apisock.Transport(info.Host)}}, nil
}

// running returns the names of the running containers.
func (e *engine) running() ([]string, error) {
	c := http.Client{Transport: e.http.Transport, Timeout: 5 * time.Second}
	res, err := c.Get("http://docker/containers/json")
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var list []struct{ Names []string }
	if err := json.NewDecoder(res.Body).Decode(&list); err != nil {
		return nil, err
	}
	var names []string
	for _, c := range list {
		if len(c.Names) > 0 {
			names = append(names, strings.TrimPrefix(c.Names[0], "/"))
		}
	}
	return names, nil
}

// hold keeps a stream of events open until ctx ends: bacon serve counts it
// as a client, so one that was started on demand does not end while the app
// runs.
func (e *engine) hold(ctx context.Context) {
	for ctx.Err() == nil {
		req, _ := http.NewRequestWithContext(ctx, "GET", "http://docker/events", nil)
		if res, err := e.http.Do(req); err == nil {
			io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
}
