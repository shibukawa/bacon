package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/pflag"

	"github.com/shibukawa/bacon/internal/image"
)

// bacon takes the commands of docker. The usual ones it runs itself, against
// bacon serve, which it starts when needed; for all others, and for flags it
// does not know, it runs the docker CLI that comes with it (bacon-docker,
// see package dockercli), which nobody needs to call directly. Under the name
// docker (bacon install docker) it shows only what docker has.

// asDocker reports whether this program was started as docker.
func asDocker() bool {
	n := strings.ToLower(filepath.Base(os.Args[0]))
	return strings.TrimSuffix(n, ".exe") == "docker"
}

// prog is the name of this program in messages.
func prog() string {
	if asDocker() {
		return "docker"
	}
	return "bacon"
}

// newFlags returns flags parsed like docker's: -abc, --name=value, and the
// end of the flags at the first argument, which is the image or container.
func newFlags(cmd string) *pflag.FlagSet {
	fs := pflag.NewFlagSet(cmd, pflag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.SetInterspersed(false)
	fs.SortFlags = false
	fs.Bool("help", false, "print usage")
	return fs
}

// parseFlags parses the arguments of cmd. A flag that bacon does not know
// hands the whole command to the docker CLI; --help prints the usage.
func parseFlags(fs *pflag.FlagSet, cmd string, args []string, synopsis string) {
	err := fs.Parse(longDashes(fs, args))
	if err == nil {
		if h, _ := fs.GetBool("help"); h {
			printUsage(fs, cmd, synopsis)
			os.Exit(0)
		}
		return
	}
	if errors.Is(err, pflag.ErrHelp) {
		printUsage(fs, cmd, synopsis)
		os.Exit(0)
	}
	if dockerCLI() != "" {
		os.Exit(delegate(append([]string{cmd}, args...)))
	}
	fmt.Fprintf(os.Stderr, "%s %s: %v\nSee '%s %s --help'.\n", prog(), cmd, err, prog(), cmd)
	os.Exit(125)
}

// longDashes accepts -name for --name, as bacon took its flags before. Only
// the leading flags are looked at, so the arguments of a command in the
// container stay as they are.
func longDashes(fs *pflag.FlagSet, args []string) []string {
	out := append([]string(nil), args...)
	for i, a := range out {
		if a == "--" || !strings.HasPrefix(a, "-") {
			break
		}
		if strings.HasPrefix(a, "--") {
			continue
		}
		name, _, _ := strings.Cut(a[1:], "=")
		if len(name) > 1 && fs.Lookup(name) != nil {
			out[i] = "-" + a
		}
	}
	return out
}

func printUsage(fs *pflag.FlagSet, cmd, synopsis string) {
	fmt.Printf("Usage:  %s %s %s\n\nOptions:\n", prog(), cmd, synopsis)
	fs.VisitAll(func(f *pflag.Flag) {
		if f.Hidden || f.Name == "help" {
			return
		}
		name := "    --" + f.Name
		if f.Shorthand != "" {
			name = "-" + f.Shorthand + ", --" + f.Name
		}
		typ, usage := pflag.UnquoteUsage(f)
		if typ != "" {
			name += " " + typ
		}
		fmt.Printf("  %-28s %s\n", name, usage)
	})
}

// dockerCLI returns the path of bacon-docker, or "" if it is not installed.
func dockerCLI() string { return findDocker(image.DefaultRoot()) }

// delegate runs a docker command with the docker CLI, against bacon serve.
func delegate(args []string) int {
	cli := dockerCLI()
	if cli == "" {
		what := "this"
		if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			what = prog() + " " + args[0]
		}
		fmt.Fprintf(os.Stderr, "%s: %s needs the docker CLI for bacon, which is not installed; get it with: bacon install docker-cli\n", prog(), what)
		return 1
	}
	e := mustEngine()
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k != "DOCKER_HOST" && k != "DOCKER_CONTEXT" {
			env = append(env, kv)
		}
	}
	return execProgram(cli, args, append(env, "DOCKER_HOST="+e.Host))
}

// fail prints an error of the daemon like docker does and returns its exit
// code.
func fail(err error) int {
	var he *httpError
	if errors.As(err, &he) {
		fmt.Fprintln(os.Stderr, "Error response from daemon:", he.msg)
	} else {
		fmt.Fprintf(os.Stderr, "%s: %v\n", prog(), err)
	}
	return 1
}

// flagSet is what commands define their flags on.
type flagSet = *pflag.FlagSet
