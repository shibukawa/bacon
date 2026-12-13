package otlp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Forwarder passes requests on to another receiver of OTLP over HTTP. What it
// cannot deliver for some time is dropped.
type Forwarder struct {
	url    string
	report func(error)
	wake   chan struct{}

	mu    sync.Mutex
	queue []Request
	size  int
}

const (
	maxForward   = 16 << 20 // bytes that wait
	forwardTries = 4
)

// ForwardURL checks the address of a receiver, like http://127.0.0.1:4318, and
// returns where traces go to.
func ForwardURL(base string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	if u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%q is not an address like http://127.0.0.1:%d", base, HTTPPort)
	}
	return strings.TrimSuffix(strings.TrimSuffix(u.String(), "/"), "/v1/traces") + "/v1/traces", nil
}

// NewForwarder returns a forwarder to a URL from ForwardURL. report is told
// when it stops working, but not again until it has worked.
func NewForwarder(url string, report func(error)) *Forwarder {
	f := &Forwarder{url: url, report: report, wake: make(chan struct{}, 1)}
	go f.run()
	return f
}

// Add queues a request.
func (f *Forwarder) Add(r Request) {
	f.mu.Lock()
	if f.size+len(r.Body) <= maxForward {
		f.queue = append(f.queue, r)
		f.size += len(r.Body)
	}
	f.mu.Unlock()
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

func (f *Forwarder) run() {
	c := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	works := true
	for range f.wake {
		for {
			f.mu.Lock()
			if len(f.queue) == 0 {
				f.mu.Unlock()
				break
			}
			r := f.queue[0]
			f.queue = f.queue[1:]
			f.size -= len(r.Body)
			f.mu.Unlock()
			var err error
			for try := range forwardTries {
				var again bool
				if again, err = f.send(c, r); err == nil || !again {
					break
				}
				if try+1 < forwardTries {
					time.Sleep(time.Second << try)
				}
			}
			if err != nil && works {
				f.report(err)
			}
			works = err == nil
		}
	}
}

// send reports whether to try again after an error.
func (f *Forwarder) send(c *http.Client, r Request) (again bool, err error) {
	q, err := http.NewRequestWithContext(context.Background(), "POST", f.url, bytes.NewReader(r.Body))
	if err != nil {
		return false, err
	}
	q.Header.Set("Content-Type", r.Type)
	if r.Encoding != "" {
		q.Header.Set("Content-Encoding", r.Encoding)
	}
	res, err := c.Do(q)
	if err != nil {
		return true, err
	}
	defer res.Body.Close()
	io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	if res.StatusCode/100 != 2 {
		return res.StatusCode == 429 || res.StatusCode == 502 || res.StatusCode == 503 || res.StatusCode == 504, fmt.Errorf("POST %s: %s", f.url, res.Status)
	}
	return false, nil
}
