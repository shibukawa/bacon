// Command bacon runs Linux containers (arm64 or x86-64, matching the host) on
// Windows without a Linux kernel.
package main

import (
	"fmt"
	"github.com/shibukawa/bacon/internal/hostos"
	"os"
	"runtime"
	"strings"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/build"
	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/monitor"
	"github.com/shibukawa/bacon/internal/shim"
	"github.com/shibukawa/bacon/internal/vfs"
	"github.com/shibukawa/bacon/internal/vm"
)

func usage() {
	if asDocker() {
		fmt.Fprint(os.Stderr, `Usage:  docker [OPTIONS] COMMAND

This docker is bacon, which runs Linux containers without a Linux kernel.

Common Commands:
  run         Create and run a new container from an image
  exec        Execute a command in a running container
  ps          List containers
  build       Build an image from a Dockerfile
  pull        Download an image from a registry
  images      List images
  logs        Fetch the logs of a container
  compose     Docker Compose
  init        Create Docker-related starter files for your project

Run 'docker COMMAND --help' for more information on a command.
`)
		os.Exit(2)
	}
	fmt.Fprint(os.Stderr, `Usage:  bacon COMMAND

bacon runs Linux containers without a Linux kernel. It takes the commands of
docker; bacon serve, which runs the containers, starts by itself when needed.

Containers:
  run         Create and run a new container from an image
  exec        Execute a command in a running container
  ps          List containers
  logs        Fetch the logs of a container
  start, stop, restart, kill, rm
  fork        Copy a running container, with its processes and memory

Images:
  build       Build an image from a Dockerfile
  pull        Download an image from a registry
  images      List images
  init        Make a Dockerfile and compose.yaml for the project here

bacon:
  ui          Open the monitor in the browser
  serve       Run bacon serve in the foreground (bacon serve stop ends it)
  service     Start bacon serve at login: install, uninstall, status
  install     Add to this machine: docker (the name docker for bacon), docker-cli,
              events (Event Viewer, macOS log, systemd journal), names (<container>.bacon.local)
  uninstall   Take back what install added
  version     Show the version
  android     Android in a container: run, pull (make the image), view (its screen),
              key, rotate, location, install (APKs), launch, logcat
  report      Show the system, its hypervisor and which backend bacon uses
              (also bacon --report), to paste into a bug report

All other commands of docker (compose, network, volume, inspect, ...) go to
the docker CLI that comes with bacon.
Run 'bacon COMMAND --help' for more information on a command.
`)
	os.Exit(2)
}

// Commands that bacon runs itself, as bacon and as docker.
var commands = map[string]func([]string) int{
	"run": cmdRun, "exec": cmdExec, "ps": cmdPs, "logs": cmdLogs,
	"start": cmdStart, "stop": cmdStop, "restart": cmdRestart, "kill": cmdKill, "rm": cmdRm,
	"build": cmdBuild, "pull": cmdPull, "images": cmdImages, "init": cmdInit,
}

// Commands of bacon alone, which docker does not have.
var baconCommands = map[string]func([]string) int{
	"fork": cmdFork, "ui": cmdUI, "serve": cmdServe, "service": cmdService,
	"install": cmdInstall, "uninstall": cmdUninstall, "rootfs": cmdRootfs,
	"report": cmdReport, "android": cmdAndroid,
}

func main() {
	cpuProfile()
	if asDocker() {
		forwardAlias() // returns if this is bacon itself
	}
	if len(os.Args) < 2 || asDocker() && strings.HasPrefix(os.Args[1], "-") {
		// docker's own help and global options, like --context.
		if asDocker() && dockerCLI() != "" {
			os.Exit(delegate(os.Args[1:]))
		}
		if len(os.Args) < 2 {
			usage()
		}
	}
	cmd, args := os.Args[1], os.Args[2:]
	switch cmd {
	case "build-step": // started by builds, not by users
		os.Exit(build.ServeStep())
	case "shim": // started by bacon serve for each container
		hostos.Disclaim() // the cameras and the microphone are allowed to bacon itself
		os.Exit(shim.Serve())
	case "convert": // started by the monitor for each file it shows
		os.Exit(monitor.Convert(args))
	case "help", "--help", "-h":
		usage()
	}
	if f, ok := commands[cmd]; ok {
		os.Exit(f(args))
	}
	if !asDocker() {
		if f, ok := baconCommands[cmd]; ok {
			os.Exit(f(args))
		}
		switch cmd {
		case "--report":
			os.Exit(cmdReport(args))
		case "version", "--version", "-v":
			fmt.Printf("bacon %s (%s, %s/%s)\n", api.Version, api.Commit(), runtime.GOOS, runtime.GOARCH)
			os.Exit(0)
		case "events", "names", "docker":
			// What bacon had before it took the commands of docker, like
			// "bacon events install".
			if len(args) == 1 && (args[0] == "install" || args[0] == "uninstall") {
				what := map[string]string{"events": "events", "names": "names", "docker": "docker-cli"}[cmd]
				fmt.Fprintf(os.Stderr, "bacon: this is now: bacon %s %s\n", args[0], what)
				os.Exit(2)
			}
		}
	}
	os.Exit(delegate(os.Args[1:]))
}

func cmdRootfs(args []string) int {
	fs := newFlags("rootfs")
	strace := fs.Bool("strace", false, "trace system calls")
	parseFlags(fs, "rootfs", args, "[--strace] HOSTDIR CMD [ARGS...]")
	if fs.NArg() < 2 {
		fmt.Fprintln(os.Stderr, "bacon rootfs requires a directory and a command.")
		return 2
	}
	root, err := vfs.NewHostDir(fs.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 1
	}
	return runContainer(root, fs.Args()[1:], *strace)
}

func runContainer(root *vfs.Inode, argv []string, strace bool) int {
	m, err := vm.NewMachine(vm.Config{RAM: 2 << 30, VCPU: 32})
	if err != nil {
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 1
	}
	defer m.Close()
	k, err := kernel.NewKernel(m, root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 1
	}
	if strace {
		k.Trace = os.Stderr
		k.TraceFaults = os.Getenv("BACON_TRACE_FAULTS") != ""
	}
	k.SetupMounts()
	_, err = k.Spawn(kernel.SpawnOptions{
		Path:   argv[0],
		Argv:   argv,
		Envp:   []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root", "TERM=xterm"},
		Stdin:  kernel.NewHostInput(os.Stdin),
		Stdout: kernel.NewHostOutput(os.Stdout),
		Stderr: kernel.NewHostOutput(os.Stderr),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "bacon: exec %s: %v\n", argv[0], err)
		return 127
	}
	code := k.Wait()
	if os.Getenv("BACON_DEBUG") != "" {
		fmt.Fprintln(os.Stderr, "container exit", code)
	}
	return code
}
