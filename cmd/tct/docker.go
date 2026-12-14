package main

import (
	"context"
	"errors"
	"path/filepath"
	"sync"

	"github.com/shibukawa/tct/internal/api"
	"github.com/shibukawa/tct/internal/dockercli"
	"github.com/shibukawa/tct/internal/monitor"
)

// defaultEngine is where the docker command for tct connects to by itself.
const defaultEngine = "tcp://127.0.0.1:2375"

// dockerFeature is the command named docker in the settings of the monitor:
// turning it on downloads the docker command for tct and makes the link,
// turning it off removes both.
type dockerFeature struct {
	inst   *dockercli.Installer
	link   *dockercli.Link
	engine string // the address of the Engine API of this tct serve

	mu   sync.Mutex
	busy bool
}

func newDockerFeature(root, engine string) *dockerFeature {
	inst := &dockercli.Installer{Dir: filepath.Join(root, "docker-cli")}
	return &dockerFeature{inst: inst, link: &dockercli.Link{Command: inst.Command()}, engine: engine}
}

func (f *dockerFeature) Status() monitor.FeatureStatus {
	st := monitor.FeatureStatus{
		Name: "docker", Title: "docker command", State: "off",
		About: "Puts a command named docker on this machine that talks to tct serve: Docker's CLI with compose and buildx, built for tct. " +
			"It is downloaded from github.com/shibukawa/bacon-contrib (about 35 MB) and only installed if it is the file that this tct knows. " +
			"docker is a link to it, so Docker's own command can stay on the machine: turning this off removes the link and the download.",
	}
	f.mu.Lock()
	busy := f.busy
	f.mu.Unlock()
	if busy {
		st.State, st.Detail = "busy", "Downloading the docker command."
		return st
	}
	link, installed := f.link.Status(), f.inst.Installed()
	switch {
	case !link.Made:
		return st
	case installed == "":
		st.State, st.Detail = "error", "The link "+link.Path+" is there, but not the command behind it. Turn this on again."
	case !link.OnPath:
		st.State, st.Detail = "error", "The link is "+link.Path+", but terminals do not look into "+filepath.Dir(link.Path)+". Add that directory to PATH."
	case link.First != "":
		st.State, st.Detail = "error", "Another docker comes first on PATH: "+link.First+". Until that changes, this one is "+f.inst.Command()
	default:
		st.State, st.Detail = "on", "docker is "+link.Path+". Terminals that are opened from now on find it."
		if installed != dockercli.Release {
			st.Detail += " A newer one is there (" + dockercli.Release + "): turn this off and on to get it."
		}
	}
	if st.State != "off" && f.engine != "" && f.engine != defaultEngine {
		st.Detail += " This tct serve does not listen on the usual address, so the command needs DOCKER_HOST=" + f.engine
	}
	return st
}

func (f *dockerFeature) Set(ctx context.Context, on bool) error {
	f.mu.Lock()
	if f.busy {
		f.mu.Unlock()
		return errors.New("the docker command is being downloaded")
	}
	f.busy = true
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.busy = false
		f.mu.Unlock()
	}()
	if !on {
		if err := f.link.Remove(); err != nil {
			return err
		}
		return f.inst.Remove()
	}
	if f.inst.Installed() != dockercli.Release {
		if err := f.inst.Install(ctx); err != nil {
			return err
		}
	}
	return f.link.Make()
}

// hostFeatures returns what the settings page can turn on and off, and
// starts what was on when the last tct serve ended. engine is the address of
// the Engine API.
func hostFeatures(d *api.Daemon, engine string) []monitor.Feature {
	fs := namesFeatures(d)
	if _, ok := dockercli.ForThisMachine(); ok {
		fs = append(fs, newDockerFeature(d.Store.Root, engine))
	}
	return fs
}
