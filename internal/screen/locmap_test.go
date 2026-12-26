package screen

import (
	"bufio"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestMapServer(t *testing.T) {
	var asked []Location
	m, err := startMap(Location{Host: true}, func(l Location) error { asked = append(asked, l); return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer m.close()
	m.cache = "" // no tiles from the disk, nor to it
	get := func(path string) *http.Response {
		r, err := http.Get(m.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := get(""); r.StatusCode != 200 {
		t.Errorf("the page: %s", r.Status)
	}
	if r := get("leaflet.js"); r.StatusCode != 200 {
		t.Errorf("leaflet: %s", r.Status)
	}
	if r, _ := http.Get(strings.Replace(m.URL, m.URL[len(m.URL)-10:], "0123456789", 1)); r.StatusCode != 404 {
		t.Errorf("without the token: %s", r.Status)
	}
	if r := get("tile/1/../2.png"); r.StatusCode == 200 {
		t.Errorf("a tile out of the cache: %s", r.Status)
	}

	ev := get("events")
	defer ev.Body.Close()
	rd := bufio.NewReader(ev.Body)
	next := func() string {
		for {
			l, err := rd.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(l, "data: ") {
				return strings.TrimSpace(l)
			}
		}
	}
	if l := next(); l != `data: {"host":true,"known":false,"lat":0,"lon":0,"alt":0}` {
		t.Errorf("first: %s", l)
	}
	r, err := http.Post(m.URL+"location", "application/json", strings.NewReader(`{"lat":51.5007,"lon":-0.1246}`))
	if err != nil || r.StatusCode != 204 {
		t.Fatalf("post: %v %v", r, err)
	}
	if len(asked) != 1 || asked[0] != (Location{Known: true, Lat: 51.5007, Lon: -0.1246}) {
		t.Errorf("asked %v", asked)
	}
	if r, _ := http.Post(m.URL+"location", "application/json", strings.NewReader(`{"lat":91,"lon":0}`)); r.StatusCode != 400 {
		t.Errorf("no such place: %s", r.Status)
	}
	go func() {
		time.Sleep(10 * time.Millisecond)
		m.located(Location{Known: true, Lat: 51.5007, Lon: -0.1246})
	}()
	if l := next(); !strings.Contains(l, `"lat":51.5007`) {
		t.Errorf("moved: %s", l)
	}
}
