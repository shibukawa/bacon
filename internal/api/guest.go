package api

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/shibukawa/bacon/internal/apisock"
	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/duplex"
	"github.com/shibukawa/bacon/internal/shim"
)

// A container that mounts the Docker socket (-v
// /var/run/docker.sock:/var/run/docker.sock) gets the Engine API there, as with
// Docker: tools like Traefik, Portainer and the docker-outside-of-docker feature
// of dev containers need it. Such a container can do all that the user can do
// with bacon, such as mount any file of theirs into another container.
//
// There is no such file on the host. The socket is made in the container, and
// the process of the container passes connections on to bacon serve (see
// shim.OnDial), so they come with the container that made them. Containers that
// do not mount the socket still cannot connect (see package guestguard).

// isDockerSocket reports whether the source of a bind mount means the Docker
// socket: the place where Docker has it, or the one of this daemon.
func (d *Daemon) isDockerSocket(src string) bool {
	// Clients on Windows may make it C:\var\run\docker.sock, and users of Git
	// Bash write //var/run/docker.sock.
	p := strings.ReplaceAll(src[len(filepath.VolumeName(src)):], `\`, "/")
	if strings.HasPrefix(src, "//") {
		p = src
	}
	p = path.Clean("/" + strings.TrimLeft(p, "/"))
	if p == "/var/run/docker.sock" || p == "/run/docker.sock" {
		return true
	}
	return filepath.Clean(src) == filepath.Join(d.Store.Root, "docker.sock") || filepath.Clean(src) == apisock.Socket(d.Store.Root)
}

// guestConn is a connection that the container c made, or with nil a program in
// the container whose own daemon this is (see nested.go).
type guestConn struct {
	*duplex.Conn
	c *Ctr
}

type callerKey struct{}

// caller returns the container that made the request, or nil if it came from
// the host.
func caller(r *http.Request) *Ctr {
	c, _ := r.Context().Value(callerKey{}).(*Ctr)
	return c
}

// guestListener passes connections of containers to an http.Server.
type guestListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *guestListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *guestListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *guestListener) Addr() net.Addr { return &net.UnixAddr{Name: "containers", Net: "unix"} }

// serveGuests answers the connections of containers until the listener that it
// returns is closed.
func (s *Server) serveGuests() *guestListener {
	l := &guestListener{conns: make(chan net.Conn), done: make(chan struct{})}
	hs := &http.Server{Handler: s, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 5 * time.Minute,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, callerKey{}, c.(guestConn).c)
		}}
	go hs.Serve(l)
	return l
}

// dialed is called when container c connects to something of bacon serve.
func (d *Daemon) dialed(c *Ctr, what string, conn *duplex.Conn) {
	if c.dialedNested(what, conn) {
		return
	}
	var serve func(net.Conn)
	switch {
	case what == shim.DialLocation && c.hasLocation():
		serve = container.ServeLocation
	case what == shim.DialCamera && c.gives(container.IsCameraDevice, container.LabelCamera):
		serve = container.ServeCamera
	case what == shim.DialMic && c.gives(container.IsMicDevice, container.LabelSound):
		serve = container.ServeMic
	}
	if serve != nil {
		go serve(conn)
		return
	}
	switch what {
	case shim.DialLocation, shim.DialCamera, shim.DialMic:
		conn.Close()
		return
	}
	if what != shim.DialDocker || d.guests == nil {
		conn.Close()
		return
	}
	d.guests.pass(guestConn{conn, c})
}

// hasLocation reports whether c was given the host's location: --device
// /dev/gnss0, or Android without the label bacon.location=off
// (container.Spec.AndroidDevices).
func (c *Ctr) hasLocation() bool {
	return c.gives(container.IsLocationDevice, container.LabelLocation)
}

// gives reports whether c has a device of the host: by --device (isDev), or
// as an Android container without label set to off
// (container.Spec.AndroidDevices).
func (c *Ctr) gives(isDev func(string) bool, label string) bool {
	for _, d := range c.Host.Devices {
		if isDev(d.PathOnHost) {
			return true
		}
	}
	return c.android() && !container.LabelOff(c.Config.Labels[label])
}

func (l *guestListener) pass(c guestConn) {
	select {
	case l.conns <- c:
	case <-l.done:
		c.Close()
	}
}

// dockerSockets are the paths where the container finds the Docker socket.
func (c *Ctr) dockerSockets() []string {
	var out []string
	for _, m := range c.mounts {
		if m.Socket {
			out = append(out, m.Guest)
		}
	}
	return out
}

// translateMounts replaces the sources of bind mounts that a container asks
// for by those on the host. With Docker they have to be paths of the host,
// which a program in a container rarely knows: the directory that is
// /workspaces/app for it is C:\src\app. bacon knows that from the mounts of the
// container. translate does it for one (see translator).
func translateMounts(host *HostConfig, translate func(string) (string, bool, error)) error {
	for i, s := range host.Binds {
		b, err := parseBind(s)
		if err != nil {
			return badRequest(err.Error())
		}
		if !strings.ContainsAny(b.Host, `/\:`) { // a volume
			continue
		}
		src, ro, err := translate(b.Host)
		if err != nil {
			return err
		}
		rest := s[len(b.Host):] // :GUEST[:OPTIONS]
		if ro && !b.ReadOnly {
			if strings.Contains(rest[1:], ":") {
				rest += ",ro"
			} else {
				rest += ":ro"
			}
		}
		host.Binds[i] = src + rest
	}
	for i := range host.Mounts {
		m := &host.Mounts[i]
		if m.Type != "bind" && m.Type != "" {
			continue
		}
		src, ro, err := translate(m.Source)
		if err != nil {
			return err
		}
		m.Source, m.ReadOnly = src, m.ReadOnly || ro
	}
	return nil
}

// translator returns what finds the sources of the bind mounts that by asks for,
// or nil if they are paths of the host.
func (d *Daemon) translator(by *Ctr) func(src string) (p string, readOnly bool, err error) {
	switch {
	case by != nil:
		return by.translate
	case d.parent != nil:
		return d.parent.translateNested
	}
	return nil
}

// translate returns the path on the host of src, the source of a bind mount
// that a program in c asked for, and whether c itself may only read it.
func (c *Ctr) translate(src string) (p string, readOnly bool, err error) {
	if c.d.isDockerSocket(src) {
		return src, false, nil
	}
	nested := c.d.parent != nil         // and so not to see other files of the host
	if filepath.IsAbs(src) && !nested { // a path that the program got from the host
		if _, err := os.Stat(src); err == nil {
			return src, false, nil
		}
	}
	if m, rest, ok := c.mountOf(src); ok {
		p := filepath.Join(m.Host, filepath.FromSlash(rest))
		if nested {
			if err := within(m.Host, p); err != nil {
				return "", false, badRequest(fmt.Sprintf("invalid mount source %s: %v", src, err))
			}
		}
		return p, m.ReadOnly, nil
	}
	if nested { // or a path that its daemon knows
		return c.d.parent.translateNested(src)
	}
	if !path.IsAbs(src) {
		return src, false, nil
	}
	return "", false, badRequest(fmt.Sprintf("invalid mount source %s: it is neither a path of the host nor in a bind mount or volume of container %s, which asked for it. The files that a container has for itself cannot be mounted into another one", src, c.Name))
}

// mountOf returns the mount of c that has the file p, and where in it.
func (c *Ctr) mountOf(p string) (m mount, rest string, ok bool) {
	if !path.IsAbs(p) {
		return m, "", false
	}
	p = path.Clean(p)
	best := -1
	for _, x := range c.mounts {
		g := path.Clean(x.Guest)
		r, in := strings.CutPrefix(p, strings.TrimSuffix(g, "/")+"/")
		if p == g {
			r, in = "", true
		}
		if in && !x.Socket && len(g) > best {
			m, rest, ok, best = x, r, true, len(g)
		}
	}
	return m, rest, ok
}

// errFromContainer refuses requests that would end bacon serve under the
// container that makes them.
var errFromContainer = &apiError{403, "bacon: containers cannot stop bacon serve"}
