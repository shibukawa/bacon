package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/shibukawa/bacon/internal/alias"
	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/brewpath"
	"github.com/shibukawa/bacon/internal/dockercli"
	"github.com/shibukawa/bacon/internal/monitor"
)

// The docker CLI for bacon is bacon-docker (Docker's CLI with compose and
// buildx, see package dockercli). Installers put it beside bacon; without
// one, "bacon install docker-cli" puts it into BACON_HOME. Nobody runs it
// directly: bacon runs it for the commands it leaves to it. The name docker,
// for bacon itself, is a choice of the user: "bacon install docker" or the
// settings of the monitor.

func dockerDir(root string) string { return filepath.Join(root, "docker-cli") }

// findDocker returns the path of bacon-docker: the one that came with bacon
// (installers put it in docker-cli next to bacon, or in /usr/lib/bacon on
// Linux), the one that "bacon install docker-cli" put into BACON_HOME, or one
// on PATH.
func findDocker(root string) string {
	name := "bacon-docker"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if self, err := baconPath(); err == nil {
		dir := filepath.Dir(self)
		for _, d := range []string{
			filepath.Join(dir, "docker-cli"),                       // Windows
			filepath.Join(dir, "..", "docker-cli"),                 // macOS: /usr/local/bacon/bin
			filepath.Join(dir, "..", "lib", "bacon", "docker-cli"), // Linux: /usr/bin
		} {
			if p := filepath.Join(d, name); isFile(p) {
				return filepath.Clean(p)
			}
		}
	}
	inst := &dockercli.Installer{Dir: dockerDir(root)}
	if inst.Installed() != "" {
		return inst.Command()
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

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// baconPath returns the path of this program, with links resolved: what the
// name docker leads to and the service runs. In Homebrew it is the path that
// brew upgrade keeps.
func baconPath() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(self); err == nil {
		self = real
	}
	return brewpath.Stable(self), nil
}

// dockerName returns the name docker for this bacon.
func dockerName() (*alias.Name, error) {
	self, err := baconPath()
	if err != nil {
		return nil, err
	}
	return &alias.Name{Target: self}, nil
}

// forwardAlias runs the bacon that this program stands for, if it is the
// docker.exe of "bacon install docker" on Windows, and ends with its exit
// code. Otherwise it returns.
func forwardAlias() {
	self, err := os.Executable()
	if err != nil {
		return
	}
	if target, ok := alias.Forward(self); ok {
		if !isFile(target) {
			fmt.Fprintf(os.Stderr, "docker: this is the name docker for bacon, which is no longer at %s; remove the name with \"bacon uninstall docker\" or reinstall bacon\n", target)
			os.Exit(1)
		}
		os.Exit(execAs(target, "docker", os.Args[1:], os.Environ()))
	}
}

// installDocker makes the name docker for bacon.
func installDocker() error {
	n, err := dockerName()
	if err != nil {
		return err
	}
	if err := n.Make(); err != nil {
		return err
	}
	st := n.Status()
	fmt.Printf("docker is now bacon (%s). Terminals that are opened from now on find it.\n", st.Path)
	switch {
	case !st.OnPath:
		fmt.Printf("%s is not on PATH: add it in the settings of your shell.\n", filepath.Dir(st.Path))
	case st.First != "":
		fmt.Printf("Another docker comes first on PATH: %s. Until that changes, use bacon.\n", st.First)
	}
	if dockerCLI() == "" {
		fmt.Println("For build, compose and the other commands, bacon needs its docker CLI: bacon install docker-cli")
	}
	return nil
}

func uninstallDocker() error {
	n, err := dockerName()
	if err != nil {
		return err
	}
	return n.Remove()
}

// installDockerCLI downloads bacon-docker into BACON_HOME, for a bacon that
// did not come with an installer.
func installDockerCLI(root string) error {
	if p := findDocker(root); p != "" {
		fmt.Printf("The docker CLI for bacon is there already: %s\n", p)
		return nil
	}
	pkg, ok := dockercli.ForThisMachine()
	if !ok {
		return fmt.Errorf("there is no docker CLI for %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	inst := &dockercli.Installer{Dir: dockerDir(root)}
	fmt.Printf("Downloading %s%s\n", dockercli.URL, pkg.File)
	if err := inst.Install(context.Background()); err != nil {
		return err
	}
	fmt.Printf("The docker CLI for bacon is installed (%s).\n", dockercli.Release)
	return nil
}

func uninstallDockerCLI(root string) error {
	return (&dockercli.Installer{Dir: dockerDir(root)}).Remove()
}

// dockerFeature is the name docker for bacon in the settings of the monitor.
type dockerFeature struct {
	name   *alias.Name
	engine string // the address of the Engine API of this bacon serve
}

func (f *dockerFeature) Status() monitor.FeatureStatus {
	st := monitor.FeatureStatus{
		Name: "docker", Title: "docker as a name for bacon", State: "off",
		About: "Terminals and tools that run docker run bacon, which takes the commands of docker and leaves compose and the like to the docker CLI that comes with it. " +
			"This takes the place of Docker's own command if that is on this machine. Turning it off removes only the name.",
	}
	link := f.name.Status()
	switch {
	case !link.Made:
		return st
	case !link.OnPath:
		st.State, st.Detail = "error", "The name is "+link.Path+", but terminals do not look into "+filepath.Dir(link.Path)+". Add that directory to PATH."
	case link.First != "":
		st.State, st.Detail = "error", "Another docker comes first on PATH: "+link.First+". Until that changes, use bacon."
	default:
		st.State, st.Detail = "on", "docker is "+link.Path+". Terminals that are opened from now on find it."
	}
	return st
}

func (f *dockerFeature) Set(_ context.Context, on bool) error {
	if on {
		return f.name.Make()
	}
	return f.name.Remove()
}

// hostFeatures returns what the settings page can turn on and off, and
// starts what was on when the last bacon serve ended. engine is the address of
// the Engine API.
func hostFeatures(d *api.Daemon, engine string) []monitor.Feature {
	fs := namesFeatures(d)
	if n, err := dockerName(); err == nil {
		fs = append(fs, &dockerFeature{name: n, engine: engine})
	}
	return fs
}

// cmdInstall adds what bacon can add to this machine.
func cmdInstall(args []string) int { return install(args, true) }

func cmdUninstall(args []string) int { return install(args, false) }

func install(args []string, on bool) int {
	verb := map[bool]string{true: "install", false: "uninstall"}[on]
	if len(args) != 1 {
		fmt.Fprintf(os.Stderr, "Usage:  bacon %s docker|docker-cli|events|names\n", verb)
		return 2
	}
	var err error
	switch args[0] {
	case "docker":
		if on {
			err = installDocker()
		} else {
			err = uninstallDocker()
		}
	case "docker-cli":
		// Not for the others: "install names" runs as administrator, and
		// must not make files of the administrator in the user's home.
		root := openStore().Root
		if on {
			err = installDockerCLI(root)
		} else {
			err = uninstallDockerCLI(root)
		}
	case "events":
		return cmdEvents([]string{verb})
	case "names":
		return cmdNames([]string{verb})
	default:
		fmt.Fprintf(os.Stderr, "Usage:  bacon %s docker|docker-cli|events|names\n", verb)
		return 2
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 1
	}
	return 0
}
