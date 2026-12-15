package main

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// activity tells whether clients use bacon serve: a request is under way, a
// stream (events, logs, a page of the monitor) is open, or a connection was
// taken over (attach, exec, builds). Connections that only wait for the next
// request do not count.
type activity struct {
	mu    sync.Mutex
	busy  map[net.Conn]bool
	since time.Time // of the last change to not busy
}

func newActivity() *activity {
	return &activity{busy: map[net.Conn]bool{}, since: time.Now()}
}

// serve runs srv on ln, keeping track of its connections.
func (a *activity) serve(srv *http.Server, ln net.Listener) error {
	srv.ConnState = func(c net.Conn, st http.ConnState) {
		switch st {
		case http.StateNew, http.StateActive, http.StateHijacked:
			a.set(c, true)
		case http.StateIdle, http.StateClosed:
			a.set(c, false)
		}
	}
	return srv.Serve(&trackListener{ln, a})
}

func (a *activity) set(c net.Conn, busy bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if busy {
		a.busy[c] = true
		return
	}
	if a.busy[c] {
		delete(a.busy, c)
		if len(a.busy) == 0 {
			a.since = time.Now()
		}
	}
}

// idleFor returns how long no client has used the server, or 0 while one does.
func (a *activity) idleFor() time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.busy) > 0 {
		return 0
	}
	return time.Since(a.since)
}

// touch counts as use now, for what is not a connection (a running container).
func (a *activity) touch() {
	a.mu.Lock()
	a.since = time.Now()
	a.mu.Unlock()
}

// trackListener hands out connections that tell activity when they close:
// the HTTP server does not report that for connections taken over.
type trackListener struct {
	net.Listener
	a *activity
}

func (l *trackListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &trackConn{Conn: c, a: l.a}, nil
}

type trackConn struct {
	net.Conn
	a    *activity
	once sync.Once
}

func (c *trackConn) Close() error {
	c.once.Do(func() { c.a.set(c, false) })
	return c.Conn.Close()
}

// CloseWrite is used by attach to end the output of a stream.
func (c *trackConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}
