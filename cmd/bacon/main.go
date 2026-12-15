// Command bacon runs Linux containers (arm64 or x86-64, matching the host) on
// Windows without a Linux kernel.
package main

import (
	"flag"
	"fmt"
	"os"
	"runtime"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/build"
	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/monitor"
	"github.com/shibukawa/bacon/internal/shim"
	"github.com/shibukawa/bacon/internal/vfs"
	"github.com/shibukawa/bacon/internal/vm"
)

func usage() {
	fmt.Fprintf(os.Stderr, `usage:
  bacon run [-it] [--rm] [-e K=V] [-v HOST:/path] [-w DIR] [-u USER] IMAGE [CMD...]
  bacon build [-t NAME] [-f FILE] [--build-arg K=V] [--target STAGE] PATH
  bacon serve [-H tcp://127.0.0.1:2375] [-ui 127.0.0.1:2370|off] [-ui-remote HOST:PORT] [-otlp http://127.0.0.1:4318]
                                                  Docker Engine API server and monitor
  bacon ui [-print] [-remote]                     open the monitor of bacon serve in the browser
  bacon fork [--name N] [-p HOST:CONTAINER] [--rm] CONTAINER
                                                  copy a running container of bacon serve
  bacon pull IMAGE
  bacon images
  bacon events install|uninstall                  show containers in Event Viewer (as administrator)
  bacon names install|uninstall                   let Windows find <container>.bacon.local (as administrator)
  bacon docker install|uninstall                  the docker command for bacon, as bacon-docker
  bacon rootfs [-strace] HOSTDIR CMD [ARGS...]     run CMD with a host directory as /
  bacon version
`)
	os.Exit(2)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "rootfs":
		os.Exit(cmdRootfs(os.Args[2:]))
	case "run":
		os.Exit(cmdRun(os.Args[2:]))
	case "build":
		os.Exit(cmdBuild(os.Args[2:]))
	case "build-step": // started by builds, not by users
		os.Exit(build.ServeStep())
	case "shim": // started by the API server for each container
		os.Exit(shim.Serve())
	case "convert": // started by the monitor for each file it shows
		os.Exit(monitor.Convert(os.Args[2:]))
	case "pull":
		os.Exit(cmdPull(os.Args[2:]))
	case "serve":
		os.Exit(cmdServe(os.Args[2:]))
	case "ui":
		os.Exit(cmdUI(os.Args[2:]))
	case "fork":
		os.Exit(cmdFork(os.Args[2:]))
	case "images":
		os.Exit(cmdImages(os.Args[2:]))
	case "events":
		os.Exit(cmdEvents(os.Args[2:]))
	case "names":
		os.Exit(cmdNames(os.Args[2:]))
	case "docker":
		os.Exit(cmdDocker(os.Args[2:]))
	case "version", "--version", "-v":
		fmt.Printf("bacon %s (%s, %s/%s)\n", api.Version, api.Commit(), runtime.GOOS, runtime.GOARCH)
	default:
		usage()
	}
}

func cmdRootfs(args []string) int {
	fs := flag.NewFlagSet("rootfs", flag.ExitOnError)
	strace := fs.Bool("strace", false, "trace system calls")
	fs.Parse(args)
	if fs.NArg() < 2 {
		usage()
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
