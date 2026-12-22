package main

import (
	"fmt"
	"net/url"
	"os"

	"github.com/shibukawa/bacon/internal/screen"
)

// cmdAndroid is bacon android. For now only view, which shows the screen of
// a container that has one (--device /dev/dri/card0).
func cmdAndroid(args []string) int {
	if len(args) == 0 || args[0] != "view" {
		fmt.Fprintln(os.Stderr, "Usage:  bacon android view CONTAINER")
		return 2
	}
	fs := newFlags("android view")
	parseFlags(fs, "android view", args[1:], "CONTAINER")
	if fs.NArg() != 1 {
		fmt.Fprintf(os.Stderr, "%s android view requires 1 argument.\n", prog())
		return 1
	}
	name := fs.Arg(0)
	var c struct{ Id string }
	if err := mustEngine().do("GET", "/containers/"+url.PathEscape(name)+"/json", nil, &c); err != nil {
		return fail(err)
	}
	switch err := screen.View(screen.ServiceName(c.Id), "bacon: "+name); err {
	case nil:
	case screen.ErrNoScreen:
		fmt.Fprintf(os.Stderr, "%s: container %s has no screen (it needs --device /dev/dri/card0 and to be running)\n", prog(), name)
		return 1
	case screen.ErrUnsupported:
		fmt.Fprintf(os.Stderr, "%s: no viewer on this system yet (macOS only)\n", prog())
		return 1
	default:
		return fail(err)
	}
	return 0
}
