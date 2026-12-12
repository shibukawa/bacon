//go:build windows

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/shibukawa/tct/internal/build"
	"github.com/shibukawa/tct/internal/image"
)

func cmdBuild(args []string) int {
	fs := flag.NewFlagSet("build", flag.ExitOnError)
	var tags, buildArgs, labels, hosts, secrets multiFlag
	fs.Var(&tags, "t", "name of the image (repeatable)")
	fs.Var(&buildArgs, "build-arg", "build argument KEY=VALUE, or KEY from the environment")
	fs.Var(&labels, "label", "image label KEY=VALUE")
	fs.Var(&hosts, "add-host", "extra /etc/hosts entry HOST:IP")
	fs.Var(&secrets, "secret", "secret for RUN --mount=type=secret: id=NAME,src=FILE or id=NAME,env=VAR")
	file := fs.String("f", "", "Dockerfile (default PATH/Dockerfile)")
	target := fs.String("target", "", "stage to build")
	noCache := fs.Bool("no-cache", false, "do not use the build cache")
	pull := fs.Bool("pull", false, "look for newer base images")
	network := fs.String("network", "", "network of RUN steps (default, none)")
	quiet := fs.Bool("q", false, "only print the image ID")
	strace := fs.Bool("strace", false, "trace system calls of RUN steps")
	fs.Parse(args)
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "tct: build:", err)
		return 1
	}
	if fs.NArg() != 1 {
		usage()
	}
	o := build.Options{
		Tags: tags, Target: *target, NoCache: *noCache, Pull: *pull, Network: *network, ExtraHosts: hosts,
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
	for _, a := range buildArgs {
		k, v, ok := strings.Cut(a, "=")
		if !ok {
			if v, ok = os.LookupEnv(k); !ok {
				continue
			}
		}
		o.BuildArgs[k] = v
	}
	for _, l := range labels {
		k, v, _ := strings.Cut(l, "=")
		o.Labels[k] = v
	}
	for _, s := range secrets {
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
