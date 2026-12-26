package screen

// The viewer's map, where one sees where the device is and sets it: a page
// (locmap/, with Leaflet) that the viewer's process serves on its own
// loopback port, under a path of a random token that only the viewer's
// window knows, so that other pages cannot set the location. The page asks
// for OpenStreetMap's tiles and Nominatim's search through the server,
// which names itself (their policies ask for it), keeps the tiles a week
// (in the user's cache) and searches at most once a second.

import (
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

//go:embed locmap
var locmapFiles embed.FS

const (
	mapUserAgent = "AndroidContainerViewer/1.0 (the map of a device's location)"
	tileURL      = "https://tile.openstreetmap.org/%s/%s/%s.png"
	searchURL    = "https://nominatim.openstreetmap.org/search?format=jsonv2&limit=8&q="
	tileMaxAge   = 7 * 24 * time.Hour
)

// mapServer is the map of one viewer.
type mapServer struct {
	URL string // of the page

	set   func(Location) error // asks the screen
	ln    net.Listener
	cache string // the tiles, "" for none
	http  *http.Client

	mu      sync.Mutex
	loc     Location
	watch   []chan Location
	searchT time.Time
}

// startMap serves the map of a device that is at loc now; set asks for it to
// be elsewhere.
func startMap(loc Location, set func(Location) error) (*mapServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	var tok [16]byte
	rand.Read(tok[:])
	base := "/" + hex.EncodeToString(tok[:]) + "/"
	m := &mapServer{URL: "http://" + ln.Addr().String() + base, set: set, ln: ln, loc: loc,
		http: &http.Client{Timeout: 20 * time.Second}}
	if d, err := os.UserCacheDir(); err == nil {
		m.cache = filepath.Join(d, "bacon", "tiles")
	}
	mux := http.NewServeMux()
	page, _ := fs.Sub(locmapFiles, "locmap")
	mux.Handle(base, http.StripPrefix(base, http.FileServerFS(page)))
	mux.HandleFunc(base+"tile/{z}/{x}/{y}", m.tile)
	mux.HandleFunc("GET "+base+"search", m.search)
	mux.HandleFunc("GET "+base+"events", m.events)
	mux.HandleFunc("POST "+base+"location", m.post)
	go http.Serve(ln, mux)
	return m, nil
}

func (m *mapServer) close() { m.ln.Close() }

// located is where the device is now (the screen said).
func (m *mapServer) located(l Location) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loc = l
	for _, c := range m.watch {
		select {
		case c <- l:
		default: // the page is slow: it gets the next
		}
	}
}

type locJSON struct {
	Host  bool    `json:"host"`
	Known bool    `json:"known"`
	Lat   float64 `json:"lat"`
	Lon   float64 `json:"lon"`
	Alt   float64 `json:"alt"`
}

// events tells the page where the device is, now and as it moves.
func (m *mapServer) events(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	c := make(chan Location, 4)
	m.mu.Lock()
	m.watch = append(m.watch, c)
	c <- m.loc
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		for i, x := range m.watch {
			if x == c {
				m.watch = append(m.watch[:i], m.watch[i+1:]...)
				break
			}
		}
		m.mu.Unlock()
	}()
	f, _ := w.(http.Flusher)
	for {
		select {
		case <-r.Context().Done():
			return
		case l := <-c:
			b, _ := json.Marshal(locJSON{l.Host, l.Known, l.Lat, l.Lon, l.Alt})
			if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
				return
			}
			if f != nil {
				f.Flush()
			}
		}
	}
}

// post is the page setting where the device is: {lat, lon[, alt]}, or
// {host: true}.
func (m *mapServer) post(w http.ResponseWriter, r *http.Request) {
	var j locJSON
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&j); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	l := Location{Host: true}
	if !j.Host {
		if j.Lat < -90 || j.Lat > 90 || j.Lon < -180 || j.Lon > 180 {
			http.Error(w, "no such place", http.StatusBadRequest)
			return
		}
		l = Location{Known: true, Lat: j.Lat, Lon: j.Lon, Alt: j.Alt}
	}
	if err := m.set(l); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

var tileNumber = regexp.MustCompile(`^[0-9]{1,7}$`)

// tile is a tile of OpenStreetMap's, from the cache if it is young enough.
func (m *mapServer) tile(w http.ResponseWriter, r *http.Request) {
	z, x, y := r.PathValue("z"), r.PathValue("x"), strings.TrimSuffix(r.PathValue("y"), ".png")
	if !tileNumber.MatchString(z) || !tileNumber.MatchString(x) || !tileNumber.MatchString(y) {
		http.NotFound(w, r)
		return
	}
	file := ""
	if m.cache != "" {
		file = filepath.Join(m.cache, z, x, y+".png")
		if st, err := os.Stat(file); err == nil && time.Since(st.ModTime()) < tileMaxAge {
			w.Header().Set("Content-Type", "image/png")
			http.ServeFile(w, r, file)
			return
		}
	}
	b, err := m.get(fmt.Sprintf(tileURL, z, x, y))
	if err != nil {
		if file != "" { // an old one is better than none
			if _, serr := os.Stat(file); serr == nil {
				http.ServeFile(w, r, file)
				return
			}
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if file != "" && os.MkdirAll(filepath.Dir(file), 0o755) == nil {
		os.WriteFile(file+".new", b, 0o644)
		os.Rename(file+".new", file)
	}
	w.Header().Set("Content-Type", "image/png")
	w.Write(b)
}

// search asks Nominatim for places, at most once a second.
func (m *mapServer) search(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" || len(q) > 200 {
		http.Error(w, "nothing to search for", http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	wait := time.Until(m.searchT.Add(time.Second))
	m.searchT = time.Now().Add(max(wait, 0))
	m.mu.Unlock()
	if wait > 0 {
		time.Sleep(wait)
	}
	b, err := m.get(searchURL + url.QueryEscape(q))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

func (m *mapServer) get(u string) ([]byte, error) {
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", mapUserAgent)
	resp, err := m.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New(resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}
