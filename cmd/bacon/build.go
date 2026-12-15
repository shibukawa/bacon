package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/shibukawa/bacon/internal/build"
	"github.com/shibukawa/bacon/internal/image"
)

// cmdBuild builds an image. Builds run in bacon serve, which docker buildx
// (part of bacon-docker) talks to; bacon builds by itself only to trace RUN
// steps (--strace), or when bacon-docker is not installed.
func cmdBuild(args []string) int {
	traced := false
	for _, a := range args {
		if a == "--" {
			break
		}
		traced = traced || a == "--strace"
	}
	if !traced && dockerCLI() != "" {
		return delegate(append([]string{"build"}, args...))
	}
	fs := newFlags("build")
	fs.SetInterspersed(true)
	tags := fs.StringArrayP("tag", "t", nil, "name of the image (repeatable)")
	buildArgs := fs.StringArray("build-arg", nil, "build argument KEY=VALUE, or KEY from the environment")
	labels := fs.StringArray("label", nil, "image label KEY=VALUE")
	hosts := fs.StringArray("add-host", nil, "extra /etc/hosts entry HOST:IP")
	secrets := fs.StringArray("secret", nil, "secret for RUN --mount=type=secret: id=NAME,src=FILE or id=NAME,env=VAR")
	file := fs.StringP("file", "f", "", "Dockerfile (default PATH/Dockerfile)")
	target := fs.String("target", "", "stage to build")
	noCache := fs.Bool("no-cache", false, "do not use the build cache")
	pull := fs.Bool("pull", false, "look for newer base images")
	network := fs.String("network", "", "network of RUN steps (default, none)")
	quiet := fs.BoolP("quiet", "q", false, "only print the image ID")
	strace := fs.Bool("strace", false, "trace system calls of RUN steps")
	parseFlags(fs, "build", args, "[OPTIONS] PATH | URL")
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "bacon: build:", err)
		return 1
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "bacon build requires exactly 1 argument.")
		return 1
	}
	o := build.Options{
		Tags: *tags, Target: *target, NoCache: *noCache, Pull: *pull, Network: *network, ExtraHosts: *hosts,
		BuildArgs: map[string]string{}, Labels: map[string]string{}, Secrets: map[string][]byte{},
	}
	if strings.Contains(fs.Arg(0), "://") {
		o.Remote, o.Dockerfile = fs.Arg(0), *file
	} else {
		o.ContextDir = fs.Arg(0)
		if *file != "" {
			o.DockerfileDir, o.Dockerfile = filepath.Dir(*file), filepath.Base(*file)
		}
	}
	for _, a := range *buildArgs {
		k, v, ok := strings.Cut(a, "=")
		if !ok {
			if v, ok = os.LookupEnv(k); !ok {
				continue
			}
		}
		o.BuildArgs[k] = v
	}
	for _, l := range *labels {
		k, v, _ := strings.Cut(l, "=")
		o.Labels[k] = v
	}
	for _, s := range *secrets {
		kv := map[string]string{}
		for _, f := range strings.Split(s, ",") {
			k, v, _ := strings.Cut(f, "=")
			kv[k] = v
		}
		switch {
		case kv["id"] != "" && kv["src"] != "":
			b, err := os.ReadFile(kv["src"])
			if err != nil {
				return fail(err)
			}
			o.Secrets[kv["id"]] = b
		case kv["id"] != "" && kv["env"] != "":
			o.Secrets[kv["id"]] = []byte(os.Getenv(kv["env"]))
		default:
			return fail(fmt.Errorf("invalid secret %q", s))
		}
	}
	if !*quiet {
		o.Progress = os.Stderr
	}
	e, err := build.NewEngine(openStore())
	if err != nil {
		return fail(err)
	}
	if *strace {
		e.Trace = os.Stderr
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	im, err := e.Build(ctx, o)
	if err != nil {
		return fail(err)
	}
	fmt.Println(im.ID)
	for _, n := range im.Names {
		fmt.Fprintln(os.Stderr, "Tagged", image.ShortName(n))
	}
	return 0
}
