package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/shibukawa/bacon/internal/screen"
)

// androidRun is bacon android run: the emulator in one command. It makes the
// image if there is none (bacon android pull, which asks about the SDK's
// license), starts the container (named android) or wakes the one there is,
// and opens its screen; with -d it opens none.
func androidRun(args []string) int {
	fs := newFlags("android run")
	name := fs.String("name", "android", "the container's name")
	detach := fs.BoolP("detach", "d", false, "start it, and open no viewer")
	accept := fs.Bool("accept-license", false, "agree to the license of the SDK's system image without reading it, if the image is made")
	parseFlags(fs, "android run", args, "[OPTIONS] [IMAGE]")
	if fs.NArg() > 1 {
		fmt.Fprintf(os.Stderr, "%s android run takes at most 1 argument.\n", prog())
		return 1
	}
	ref := "android:34"
	if fs.NArg() == 1 {
		ref = fs.Arg(0)
	}
	e := mustEngine()
	var c struct {
		State struct {
			Running, Paused bool
		}
	}
	ctr := "/containers/" + url.PathEscape(*name)
	err := e.do("GET", ctr+"/json", nil, &c)
	switch he := (*httpError)(nil); {
	case err == nil && c.State.Paused:
		if err := e.do("POST", ctr+"/unpause", nil, nil); err != nil {
			return fail(err)
		}
	case err == nil && !c.State.Running:
		if err := e.do("POST", ctr+"/start", nil, nil); err != nil {
			return fail(err)
		}
	case err == nil:
	case errors.As(err, &he) && he.code == 404:
		if code := ensureAndroidImage(e, ref, *accept); code != 0 {
			return code
		}
		if code := cmdRun([]string{"-d", "--name", *name, ref}); code != 0 {
			return code
		}
	default:
		return fail(err)
	}
	if err := waitScreen(*name, time.Minute); err != nil {
		return screenErr(*name, err)
	}
	if *detach {
		_, svc, err := androidScreen(*name)
		if err != nil {
			return fail(err)
		}
		printDevices(*name, svc)
		return 0
	}
	return androidView([]string{*name})
}

// ensureAndroidImage makes the image ref with bacon android pull if it is
// one that the pull makes and is not there yet.
func ensureAndroidImage(e *engine, ref string, accept bool) int {
	if err := e.do("GET", "/images/"+url.PathEscape(ref)+"/json", nil, nil); err == nil {
		return 0
	} else if he := (*httpError)(nil); !errors.As(err, &he) || he.code != 404 {
		return fail(err)
	}
	if !isPulledAndroid(ref) {
		return 0 // bacon run pulls it from its registry
	}
	fmt.Fprintf(os.Stderr, "%s is not here yet: making it (bacon android pull)\n", ref)
	var args []string
	if accept {
		args = append(args, "--accept-license")
	}
	if arch, ok := strings.CutPrefix(strings.TrimPrefix(ref, "android:"), "34-hybrid-"); ok {
		switch arch {
		case "x86_64":
			args = append(args, "--arch", "amd64")
		default:
			args = append(args, "--arch", arch)
		}
	}
	return androidPull(args)
}

// isPulledAndroid reports whether ref names an image that bacon android
// pull makes, which no registry has: android:34 and android:34-hybrid-ARCH.
func isPulledAndroid(ref string) bool {
	ref = strings.TrimPrefix(ref, "docker.io/library/")
	return ref == "android:34" || ref == "android:34-hybrid-arm64" || ref == "android:34-hybrid-x86_64"
}

// isAndroidName reports whether ref is android, of any tag, without a
// registry: Docker Hub has no library/android (it answers 401), so that is
// one of the images that the pull makes, or a mistake for one.
func isAndroidName(ref string) bool {
	ref = strings.TrimPrefix(ref, "docker.io/library/")
	repo, _, _ := strings.Cut(ref, "@")
	repo, _, _ = strings.Cut(repo, ":")
	return repo == "android"
}

// waitScreen waits until the container's screen takes viewers: it does once
// the container's kernel started.
func waitScreen(name string, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		_, svc, err := androidScreen(name)
		if err != nil {
			return err
		}
		c, err := screen.Dial(svc)
		if err == nil {
			c.Close()
			return nil
		}
		if err != screen.ErrNoScreen || time.Now().After(deadline) {
			return err
		}
		time.Sleep(200 * time.Millisecond)
	}
}
