package api

import (
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
)

// The API has no authentication, and guestguard only sees which program
// connects. A browser connects for any web page, also for one that a container
// serves, so requests that a page made are refused here. Docker clients send
// none of the headers that give a page away.

var hostName = sync.OnceValue(func() string {
	n, _ := os.Hostname()
	return n
})

// checkBrowser returns an error for requests made by web pages.
func (s *Server) checkBrowser(r *http.Request) error {
	// Browsers add Origin to all requests of pages that can change something.
	// Sec-Fetch-Site is "none" if the user entered the address.
	if site := r.Header.Get("Sec-Fetch-Site"); len(r.Header["Origin"]) > 0 || site != "" && site != "none" {
		return &apiError{403, "bacon: the Docker Engine API does not accept requests from web pages"}
	}
	// A page of a site whose name was changed to resolve to this machine (DNS
	// rebinding) counts as the same site for the browser, which then sends
	// neither. The name is still in Host. The daemon of a container is not on
	// this machine; others reach it by the names of the container.
	if s.D.parent == nil && !s.knownHost(r.Host) {
		return &apiError{403, "bacon: the Docker Engine API was reached under an unknown host name; use an IP address, localhost or the name given to bacon serve -H"}
	}
	return nil
}

// knownHost reports whether a Host header names this machine in a way that
// nobody else controls.
func (s *Server) knownHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"), ".")
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	// Docker clients that use a pipe or socket, here through some forwarder,
	// send "api.moby.localhost", older ones "docker". Browsers always send a
	// name, so a request without one is fine.
	for _, known := range []string{"", "localhost", "docker", hostName(), s.Host} {
		if strings.EqualFold(host, known) {
			return true
		}
	}
	const local = ".localhost" // always this machine
	return len(host) > len(local) && strings.EqualFold(host[len(host)-len(local):], local)
}
