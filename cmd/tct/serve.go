//go:build windows

package main

import (
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/shibukawa/tct/internal/api"
)

func cmdServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	host := fs.String("H", "tcp://127.0.0.1:2375", "listen address (tcp://HOST:PORT)")
	trace := fs.Bool("trace", false, "log API requests")
	fs.Parse(args)
	d, err := api.NewDaemon(openStore())
	if err != nil {
		fmt.Fprintln(os.Stderr, "tct:", err)
		return 1
	}
	if *trace {
		d.Trace = os.Stderr
	}
	addr := strings.TrimPrefix(*host, "tcp://")
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "tct:", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "tct: Docker Engine API listening on tcp://%s\n", ln.Addr())
	fmt.Fprintf(os.Stderr, "tct: use it with: set DOCKER_HOST=tcp://%s\n", ln.Addr())
	if err := http.Serve(ln, api.NewServer(d)); err != nil {
		fmt.Fprintln(os.Stderr, "tct:", err)
		return 1
	}
	return 0
}
