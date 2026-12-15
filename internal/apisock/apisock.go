// Package apisock is where bacon serve takes requests of the Docker Engine
// API. By default that is a socket of the user, in BACON_HOME (a named pipe on
// Windows), so neither other users nor web pages can reach it; tcp:// is
// there for those who ask for it.
package apisock

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// Listen takes requests on host: tcp://HOST:PORT, unix:///PATH or, on
// Windows, npipe:////./pipe/NAME.
func Listen(host string) (net.Listener, error) {
	proto, addr, ok := strings.Cut(host, "://")
	if !ok {
		return nil, fmt.Errorf("%s: want tcp://HOST:PORT, unix:///PATH or npipe:////./pipe/NAME", host)
	}
	switch proto {
	case "tcp":
		return net.Listen("tcp", addr)
	case "unix":
		return listenUnix(addr)
	case "npipe":
		return listenPipe(addr)
	}
	return nil, fmt.Errorf("%s: unknown protocol %s", host, proto)
}

// Dial connects to host, see Listen.
func Dial(ctx context.Context, host string) (net.Conn, error) {
	proto, addr, ok := strings.Cut(host, "://")
	if !ok {
		return nil, fmt.Errorf("%s: not an address of the Engine API", host)
	}
	switch proto {
	case "tcp", "unix":
		var d net.Dialer
		return d.DialContext(ctx, proto, addr)
	case "npipe":
		return dialPipe(ctx, addr)
	}
	return nil, fmt.Errorf("%s: unknown protocol %s", host, proto)
}

// Transport returns an HTTP transport whose connections all go to host,
// whatever the URL says. Requests should use http://docker/..., a host name
// that the API takes from clients of a socket.
func Transport(host string) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return Dial(ctx, host)
		},
		IdleConnTimeout: 30 * time.Second,
	}
}
