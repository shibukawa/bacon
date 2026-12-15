package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/dockercli"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/monitor"
)

// bacon has the Docker Engine API but no docker command. The one for it is
// bacon-docker (Docker's CLI with compose and buildx, see package dockercli).
// It is installed with bacon: by its installer, or until there is one by
// "bacon docker install". What stays a choice is the name docker for it, which
// takes the place of Docker's own command: that is in the settings of the
// monitor.

// defaultEngine is where bacon-docker connects to by itself.
const defaultEngine = "tcp://127.0.0.1:2375"

func dockerDir(root string) string { return filepath.Join(root, "docker-cli") }

// findDocker returns the path of bacon-docker: the one that "bacon docker
// install" put into BACON_HOME, or one on PATH, which an installer put there.
func findDocker(root string) string {
	inst := &dockercli.Installer{Dir: dockerDir(root)}
	if inst.Installed() != "" {
		return inst.Command()
	}
	name := "bacon-docker"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	p, err := exec.LookPath(name)
	if err != nil {
		return ""
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	return p
}

// cmdDocker installs or removes bacon-docker for this user.
func cmdDocker(args []string) int {
	if len(args) != 1 || args[0] != "install" && args[0] != "uninstall" {
		usage()
	}
	root := image.DefaultRoot()
	inst := &dockercli.Installer{Dir: dockerDir(root)}
	link := &dockercli.Link{Command: inst.Command()}
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 1
	}
	if args[0] == "uninstall" {
		// The names first: they are of no use without the program.
		if err := errors.Join(link.Remove(), link.Unpublish(), inst.Remove()); err != nil {
			return fail(err)
		}
		return 0
	}
	pkg, ok := dockercli.ForThisMachine()
	if !ok {
		return fail(fmt.Errorf("there is no docker command for %s/%s", runtime.GOOS, runtime.GOARCH))
	}
	if inst.Installed() != dockercli.Release {
		fmt.Printf("Downloading %s%s\n", dockercli.URL, pkg.File)
		if err := inst.Install(context.Background()); err != nil {
			return fail(err)
		}
	}
	if err := link.Publish(); err != nil {
		return fail(err)
	}
	fmt.Printf("%s is installed (%s). Terminals that are opened from now on find it as bacon-docker.\n", inst.Command(), dockercli.Release)
	if st := link.Status(); !st.OnPath {
		fmt.Printf("%s is not on PATH: add it in the settings of your shell.\n", filepath.Dir(st.Path))
	}
	fmt.Println("To have it as docker too, turn on \"docker as a name for bacon-docker\" in the settings of the monitor: bacon ui")
	return 0
}

// dockerFeature is the name docker for bacon-docker in the settings of the
// monitor. It installs nothing.
type dockerFeature struct {
	root   string
	engine string // the address of the Engine API of this bacon serve

	// For tests: the directory and registry key of the links, see dockercli.Link.
	dir, key string
}

func (f *dockerFeature) link() (*dockercli.Link, bool) {
	cmd := findDocker(f.root)
	return &dockercli.Link{Command: cmd, Dir: f.dir, Key: f.key}, cmd != ""
}

const howToInstall = "bacon-docker is not installed. Install it with: bacon docker install"

func (f *dockerFeature) Status() monitor.FeatureStatus {
	st := monitor.FeatureStatus{
		Name: "docker", Title: "docker as a name for bacon-docker", State: "off",
		About: "bacon-docker is the docker command for bacon: Docker's CLI with compose and buildx, set up to talk to bacon serve. " +
			"This also gives it the name docker, in place of Docker's own command if that is on this machine. Turning it off removes only the name.",
	}
	l, ok := f.link()
	if !ok {
		st.Detail = howToInstall
		return st
	}
	link := l.Status()
	switch {
	case !link.Made:
		return st
	case !link.OnPath:
		st.State, st.Detail = "error", "The name is "+link.Path+", but terminals do not look into "+filepath.Dir(link.Path)+". Add that directory to PATH."
	case link.First != "":
		st.State, st.Detail = "error", "Another docker comes first on PATH: "+link.First+". Until that changes, use bacon-docker."
	default:
		st.State, st.Detail = "on", "docker is "+link.Path+". Terminals that are opened from now on find it."
	}
	if f.engine != "" && f.engine != defaultEngine {
		st.Detail += " This bacon serve does not listen on the usual address, so the command needs DOCKER_HOST=" + f.engine
	}
	return st
}

func (f *dockerFeature) Set(_ context.Context, on bool) error {
	l, ok := f.link()
	if !ok {
		if !on {
			return nil
		}
		return errors.New(howToInstall)
	}
	if on {
		return l.Make()
	}
	return l.Remove()
}

// hostFeatures returns what the settings page can turn on and off, and
// starts what was on when the last bacon serve ended. engine is the address of
// the Engine API.
func hostFeatures(d *api.Daemon, engine string) []monitor.Feature {
	fs := namesFeatures(d)
	if _, ok := dockercli.ForThisMachine(); ok {
		fs = append(fs, &dockerFeature{root: d.Store.Root, engine: engine})
	}
	return fs
}
