//go:build windows

package api

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Like in Docker, waiting for "not running" (docker wait) ends at once for a
// container that was never started, while "next-exit" (docker run) waits.
func TestWaitCreated(t *testing.T) {
	s := testServer(t, t.TempDir())
	c := addCtr(t, s, "created", HostConfig{}, NetworkingConfig{})
	c.exitCh = make(chan struct{})
	wait := func(query string) chan string {
		done := make(chan string, 1)
		go func() {
			w := httptest.NewRecorder()
			s.ServeHTTP(w, httptest.NewRequest("POST", "http://localhost/containers/"+c.ID+"/wait"+query, nil))
			done <- w.Body.String()
		}()
		return done
	}
	for _, q := range []string{"", "?condition=not-running"} {
		select {
		case b := <-wait(q):
			if !strings.Contains(b, `"StatusCode":0`) {
				t.Errorf("wait%s: %s", q, b)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("wait%s hangs", q)
		}
	}
	next := wait("?condition=next-exit")
	select {
	case b := <-next:
		t.Errorf("next-exit returned before the container ran: %s", b)
	case <-time.After(100 * time.Millisecond):
	}
	c.mu.Lock()
	c.exitCode = 3
	close(c.nextExitLocked())
	c.mu.Unlock()
	select {
	case b := <-next:
		if !strings.Contains(b, `"StatusCode":3`) {
			t.Errorf("next-exit: %s", b)
		}
	case <-time.After(5 * time.Second):
		t.Error("next-exit hangs after the exit")
	}
}
