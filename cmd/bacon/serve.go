package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/apisock"
	"github.com/shibukawa/bacon/internal/guestguard"
	"github.com/shibukawa/bacon/internal/hostos"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/otlp"
	"github.com/shibukawa/bacon/internal/pcache"
	"github.com/shibukawa/bacon/internal/vm"
)

// bacon serve runs the Docker Engine API and the monitor. Other commands
// start one in the background when there is none (see startEngine), which
// ends by itself when nothing uses it; started by hand, by bacon service or
// by the tray app, it stays.

func cmdServe(args []string) int {
	if len(args) > 0 && args[0] == "stop" {
		return cmdServeStop(args[1:])
	}
	root := image.DefaultRoot()
	fs := newFlags("serve")
	hostFlag := fs.StringArrayP("host", "H", nil, "listen address: unix:///PATH, npipe:////./pipe/NAME or tcp://HOST:PORT (repeatable; default "+apisock.Default(root)+")")
	trace := fs.Bool("trace", false, "log API requests")
	ui := fs.String("ui", defaultUI, "listen address of the monitor (HOST:PORT, only on this machine), or off")
	remote := fs.String("ui-remote", "", "also serve the monitor for looking from other machines on HOST:PORT, like 0.0.0.0:2371; it has no values of environment variables or contents of files")
	forward := fs.String("otlp", "", "also send the traces of containers to this address, like http://127.0.0.1:4318")
	idle := fs.Duration("idle", 0, "end when no container has run and no client has been connected for this long (0: never)")
	parseFlags(fs, "serve", args, "[OPTIONS] | stop")
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "bacon serve takes no arguments besides stop.")
		return 2
	}
	hosts := *hostFlag
	if len(hosts) == 0 {
		hosts = []string{apisock.Default(root)}
	}
	if *forward != "" {
		url, err := otlp.ForwardURL(*forward)
		if err != nil {
			fmt.Fprintln(os.Stderr, "bacon: -otlp:", err)
			return 2
		}
		*forward = url
	}
	var lns []net.Listener
	for _, h := range hosts {
		if !strings.Contains(h, "://") {
			h = "tcp://" + h
		}
		ln, err := apisock.Listen(h)
		if err != nil {
			fmt.Fprintln(os.Stderr, "bacon:", err)
			return 1
		}
		lns = append(lns, ln)
	}
	d, err := api.NewDaemon(openStore())
	if err != nil {
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 1
	}
	// What the settings page set, before the page cache is made.
	applySettings(d, d.Store.Root, *forward)
	// Keep the shared page cache alive between container runs: its section
	// lasts while some process has it open.
	pcache.Default(d.Store.Root, vm.CacheUnit())
	if *trace {
		d.Trace = os.Stderr
	}
	srv := api.NewServer(d)
	var engine string // what clients are told to use
	for i, ln := range lns {
		h := hosts[i]
		if !strings.Contains(h, "://") {
			h = "tcp://" + h
		}
		if strings.HasPrefix(h, "tcp://") {
			h = "tcp://" + ln.Addr().String()
			srv.Host, _, _ = net.SplitHostPort(strings.TrimPrefix(hosts[i], "tcp://"))
		}
		fmt.Fprintf(os.Stderr, "bacon: Docker Engine API listening on %s\n", h)
		if engine == "" || strings.HasPrefix(engine, "tcp://") && !strings.HasPrefix(h, "tcp://") {
			engine = h
		}
	}
	fmt.Fprintf(os.Stderr, "bacon: use it with: %s %s\n", hostos.SetEnvCommand, hostos.QuoteEnv("DOCKER_HOST", engine))
	act := newActivity()
	stop := make(chan struct{})
	srv.Shutdown = func() { close(stop) }
	features := hostFeatures(d, engine) // also without the page that changes them
	var mon func()
	if *ui != "off" {
		var err error
		if mon, err = serveUI(d, engine, *ui, *remote, features, serveOptions(d, d.Store.Root, *forward), act); err != nil { // not needed to run containers
			fmt.Fprintln(os.Stderr, "bacon: the monitor is not available:", err)
		}
	}
	if err := writeEngine(root, engine); err != nil {
		fmt.Fprintln(os.Stderr, "bacon:", err)
	}
	// After the hooks of the monitor are set, as the containers report to them.
	d.StartByPolicy()
	failed := make(chan error, len(lns))
	for _, ln := range lns {
		hs := &http.Server{Handler: srv, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: time.Minute}
		go func() { failed <- act.serve(hs, guestguard.Listener(ln, os.Stderr)) }()
	}
	var tick <-chan time.Time
	if *idle > 0 {
		t := time.NewTicker(min(*idle/4, 5*time.Second))
		defer t.Stop()
		tick = t.C
	}
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	reload := make(chan os.Signal, 1)
	if len(reloadSignals) > 0 {
		signal.Notify(reload, reloadSignals...)
	}
	code := 0
loop:
	for {
		select {
		case <-sigs:
			code = 130
			break loop
		case <-reload:
			if err := setRegistries(d.Store.Root); err != nil {
				fmt.Fprintf(os.Stderr, "bacon: the registry settings stay as they were: %v\n", err)
			} else {
				d.Reloaded()
				fmt.Fprintln(os.Stderr, "bacon: read the registry settings and certs.d again")
			}
		case err := <-failed:
			fmt.Fprintln(os.Stderr, "bacon:", err)
			code = 1
			break loop
		case <-stop:
			fmt.Fprintln(os.Stderr, "bacon: stopped on request")
			break loop
		case <-tick:
			if d.Busy() {
				act.touch()
			} else if act.idleFor() >= *idle {
				fmt.Fprintf(os.Stderr, "bacon: nothing used bacon serve for %v; ending\n", *idle)
				break loop
			}
		}
	}
	for _, ln := range lns {
		ln.Close()
	}
	removeEngine(root)
	if mon != nil {
		mon()
	}
	d.Close()
	return code
}

// cmdServeStop stops the running bacon serve and its containers.
func cmdServeStop(args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "bacon serve stop takes no arguments.")
		return 2
	}
	root := image.DefaultRoot()
	e := runningEngine(root)
	if e == nil {
		fmt.Fprintln(os.Stderr, "bacon: bacon serve is not running")
		return 0
	}
	if err := e.shutdown(); err != nil {
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 1
	}
	return 0
}
