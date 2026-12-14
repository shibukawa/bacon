// Command tct runs Linux containers (arm64 or x86-64, matching the host) on
// Windows without a Linux kernel.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/shibukawa/tct/internal/build"
	"github.com/shibukawa/tct/internal/kernel"
	"github.com/shibukawa/tct/internal/monitor"
	"github.com/shibukawa/tct/internal/shim"
	"github.com/shibukawa/tct/internal/vfs"
	"github.com/shibukawa/tct/internal/vm"
)

func usage() {
	fmt.Fprintf(os.Stderr, `usage:
  tct run [-it] [--rm] [-e K=V] [-v HOST:/path] [-w DIR] [-u USER] IMAGE [CMD...]
  tct build [-t NAME] [-f FILE] [--build-arg K=V] [--target STAGE] PATH
  tct serve [-H tcp://127.0.0.1:2375] [-ui 127.0.0.1:2370|off] [-ui-remote HOST:PORT] [-otlp http://127.0.0.1:4318]
                                                Docker Engine API server and monitor
  tct ui [-print] [-remote]                     open the monitor of tct serve in the browser
  tct fork [--name N] [-p HOST:CONTAINER] [--rm] CONTAINER
                                                copy a running container of tct serve
  tct pull IMAGE
  tct images
  tct events install|uninstall                  show containers in Event Viewer (as administrator)
  tct names install|uninstall                   let Windows find <container>.tct.local (as administrator)
  tct docker install|uninstall                  the docker command for tct, as bacon-docker
  tct rootfs [-strace] HOSTDIR CMD [ARGS...]   run CMD with a host directory as /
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
		fmt.Fprintln(os.Stderr, "tct:", err)
		return 1
	}
	return runContainer(root, fs.Args()[1:], *strace)
}

func runContainer(root *vfs.Inode, argv []string, strace bool) int {
	m, err := vm.NewMachine(vm.Config{RAM: 2 << 30, VCPU: 32})
	if err != nil {
		fmt.Fprintln(os.Stderr, "tct:", err)
		return 1
	}
	defer m.Close()
	k, err := kernel.NewKernel(m, root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "tct:", err)
		return 1
	}
	if strace {
		k.Trace = os.Stderr
		k.TraceFaults = os.Getenv("TCT_TRACE_FAULTS") != ""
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
		fmt.Fprintf(os.Stderr, "tct: exec %s: %v\n", argv[0], err)
		return 127
	}
	code := k.Wait()
	if os.Getenv("TCT_DEBUG") != "" {
		fmt.Fprintln(os.Stderr, "container exit", code)
	}
	return code
}
