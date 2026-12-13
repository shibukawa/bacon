//go:build windows

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestParseTime(t *testing.T) {
	for s, want := range map[string]time.Time{
		"12": time.Unix(12, 0), "12.5": time.Unix(12, 5e8), "12.000000007": time.Unix(12, 7),
	} {
		if got, err := parseTime(s); err != nil || !got.Equal(want) {
			t.Errorf("%s: %v %v", s, got, err)
		}
	}
	for _, s := range []string{"5m", "2026-01-02", "1.x", "1.-5", "1.0000000001"} {
		if got, err := parseTime(s); err == nil {
			t.Errorf("%s: %v", s, got)
		}
	}
}

// getEvents asks for events until the request ends by itself.
func getEvents(t *testing.T, d *Daemon, query string) (int, []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	w := httptest.NewRecorder()
	(&Server{D: d}).eventsH(w, httptest.NewRequest("GET", "/events?"+query, nil).WithContext(ctx))
	if ctx.Err() != nil {
		t.Errorf("%s: did not end", query)
	}
	var got []string
	if w.Code == 200 {
		for dec := json.NewDecoder(w.Body); dec.More(); {
			var ev event
			if err := dec.Decode(&ev); err != nil {
				t.Fatal(err)
			}
			got = append(got, ev.Action)
		}
	}
	return w.Code, got
}

func unix(at time.Time) string { return fmt.Sprintf("%d.%09d", at.Unix(), at.Nanosecond()) }

func TestEvents(t *testing.T) {
	d := &Daemon{events: newBroadcaster()}
	c := &Ctr{d: d, ID: "abc123", Name: "web-1", Config: ContainerConfig{Image: "localhost:5000/nginx:alpine", Labels: map[string]string{"project": "p"}}}
	c.event("start", nil)
	c.event("health_status: healthy", nil)
	d.event("volume", "create", "data", nil)
	c.event("die", map[string]string{"exitCode": "3"})
	time.Sleep(20 * time.Millisecond)
	now := time.Now()
	for filters, want := range map[string]string{
		`{}`:                                      "start,health_status: healthy,create,die",
		`{"type":["container"]}`:                  "start,health_status: healthy,die",
		`{"event":["die","start"]}`:               "start,die",
		`{"event":{"health_status":true}}`:        "health_status: healthy",
		`{"container":["web-1"],"event":["die"]}`: "die",
		`{"container":["abc"],"event":["die"]}`:   "die",
		`{"container":["db"]}`:                    "",
		`{"label":["project=p"],"event":["die"]}`: "die",
		`{"label":["project=p","other"]}`:         "",
		`{"image":["localhost:5000/nginx"]}`:      "start,health_status: healthy,die",
		`{"image":["localhost"]}`:                 "",
		`{"volume":["data"]}`:                     "create",
	} {
		code, got := getEvents(t, d, "until="+unix(now)+"&filters="+url.QueryEscape(filters))
		if code != 200 || strings.Join(got, ",") != want {
			t.Errorf("%s: %d %q", filters, code, got)
		}
	}
	if _, got := getEvents(t, d, "since="+unix(now)+"&until="+unix(now)); got != nil {
		t.Errorf("old events: %q", got)
	}
	for _, q := range []string{"since=5m", "since=2&until=1", "filters=x", "filters=" + url.QueryEscape(`{"nme":["x"]}`)} {
		if code, _ := getEvents(t, d, q); code != 400 {
			t.Errorf("%s: %d", q, code)
		}
	}
	// New events until a time to come.
	time.AfterFunc(100*time.Millisecond, func() { c.event("restarted", nil) })
	if _, got := getEvents(t, d, "since="+unix(now)+"&until="+unix(time.Now().Add(500*time.Millisecond))); strings.Join(got, ",") != "restarted" {
		t.Errorf("got %q", got)
	}
}

func TestEventLimit(t *testing.T) {
	d := &Daemon{events: newBroadcaster()}
	for i := range eventLimit + 5 {
		d.event("volume", fmt.Sprint(i), "v", nil)
	}
	past, _ := d.events.subscribe()
	if len(past) != eventLimit || past[0].Action != "5" {
		t.Errorf("%d events from %s", len(past), past[0].Action)
	}
}
