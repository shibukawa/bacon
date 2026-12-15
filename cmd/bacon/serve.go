package main

import (
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/shibukawa/bacon/internal/hostos"
	"github.com/shibukawa/bacon/internal/pcache"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/guestguard"
	"github.com/shibukawa/bacon/internal/otlp"
)

func cmdServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	host := fs.String("H", "tcp://127.0.0.1:2375", "listen address (tcp://HOST:PORT)")
	trace := fs.Bool("trace", false, "log API requests")
	ui := fs.String("ui", defaultUI, "listen address of the monitor (HOST:PORT, only on this machine), or off")
	remote := fs.String("ui-remote", "", "also serve the monitor for looking from other machines on HOST:PORT, like 0.0.0.0:2371; it has no values of environment variables or contents of files")
	forward := fs.String("otlp", "", "also send the traces of containers to this address, like http://127.0.0.1:4318")
	fs.Parse(args)
	if *forward != "" {
		url, err := otlp.ForwardURL(*forward)
		if err != nil {
			fmt.Fprintln(os.Stderr, "bacon: -otlp:", err)
			return 2
		}
		*forward = url
	}
	d, err := api.NewDaemon(openStore())
	if err != nil {
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 1
	}
	// Keep the shared page cache alive between container runs: its section
	// lasts while some process has it open.
	pcache.Default(d.Store.Root)
	d.ForwardTo = *forward
	if *trace {
		d.Trace = os.Stderr
	}
	addr := strings.TrimPrefix(*host, "tcp://")
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "bacon: Docker Engine API listening on tcp://%s\n", ln.Addr())
	fmt.Fprintf(os.Stderr, "bacon: use it with: %s DOCKER_HOST=tcp://%s\n", hostos.SetEnvCommand, ln.Addr())
	features := hostFeatures(d, "tcp://"+ln.Addr().String()) // also without the page that changes them
	if *ui != "off" {
		if err := serveUI(d, "tcp://"+ln.Addr().String(), *ui, *remote, features); err != nil { // not needed to run containers
			fmt.Fprintln(os.Stderr, "bacon: the monitor is not available:", err)
		}
	}
	srv := api.NewServer(d)
	srv.Host, _, _ = net.SplitHostPort(addr)
	if err := http.Serve(guestguard.Listener(ln, os.Stderr), srv); err != nil {
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 1
	}
	return 0
}
