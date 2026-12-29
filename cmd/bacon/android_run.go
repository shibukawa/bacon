package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/shibukawa/bacon/internal/androidimg"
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
	ref := "android:17"
	if fs.NArg() == 1 {
		ref = canonicalAndroid(fs.Arg(0))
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
	version, arch, ok := pulledAndroid(ref)
	if !ok {
		return 0 // bacon run pulls it from its registry
	}
	fmt.Fprintf(os.Stderr, "%s is not here yet: making it (bacon android pull)\n", ref)
	// The flags first: android pull's flags end at its argument.
	var args []string
	if accept {
		args = append(args, "--accept-license")
	}
	switch arch {
	case "":
	case "x86_64":
		args = append(args, "--arch", "amd64")
	default:
		args = append(args, "--arch", arch)
	}
	return androidPull(append(args, strconv.Itoa(version)))
}

// isPulledAndroid reports whether ref names an image that bacon android
// pull makes, which no registry has: android:17 and android:17-ARCH (and
// those of the other versions; their SDK's levels, android:34, as the
// images were named before).
func isPulledAndroid(ref string) bool { _, _, ok := pulledAndroid(ref); return ok }

// pulledAndroid is the version and processor (arm64, x86_64; "" for the
// host's) of an image that bacon android pull makes.
func pulledAndroid(ref string) (version int, arch string, ok bool) {
	tag, found := strings.CutPrefix(strings.TrimPrefix(ref, "docker.io/library/"), "android:")
	if !found {
		return 0, "", false
	}
	num, arch, _ := strings.Cut(tag, "-")
	arch = strings.TrimPrefix(arch, "hybrid-")
	n, err := strconv.Atoi(num)
	if err != nil || androidimg.VersionOf(n) == 0 || arch != "" && arch != "arm64" && arch != "x86_64" {
		return 0, "", false
	}
	return n, arch, true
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

// canonicalAndroid is the name that the pull gives the image that ref
// names, if it names one by an older name (android:34-hybrid-x86_64,
// android:34): android:14-x86_64, android:14. Other refs stay.
func canonicalAndroid(ref string) string {
	n, arch, ok := pulledAndroid(ref)
	if !ok {
		return ref
	}
	name := "android:" + strconv.Itoa(androidimg.VersionOf(n))
	if arch != "" {
		name += "-" + arch
	}
	return name
}
