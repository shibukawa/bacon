package bacontest

import (
	"archive/tar"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeEngine is the part of bacon's Engine API that bacontest uses.
type fakeEngine struct {
	mu      sync.Mutex
	ctrs    map[string]*fakeCtr // by ID
	images  map[string]string   // ref -> ID
	pulls   int
	nextID  int
	nextPrt int
	// exec answers commands; nil: exit code 0, no output.
	exec func(c *fakeCtr, cmd []string) (int, string)
	// output is what new containers write.
	output string
	// notBacon answers like Docker.
	notBacon bool
}

type fakeCtr struct {
	ID, Name string
	Labels   map[string]string
	Env      []string
	Running  bool
	Created  time.Time
	Ports    map[string]int // published, by container port
	Files    map[string]string
	Output   string
	ForkedOf string
}

func newFake(t *testing.T) *fakeEngine {
	t.Helper()
	f := &fakeEngine{ctrs: map[string]*fakeCtr{}, images: map[string]string{}, nextPrt: 40000}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := newClient("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	testEngine = c
	t.Cleanup(func() { testEngine = nil })
	return f
}

func (f *fakeEngine) lookupLocked(ref string) *fakeCtr {
	if c := f.ctrs[ref]; c != nil {
		return c
	}
	for _, c := range f.ctrs {
		if c.Name == ref {
			return c
		}
	}
	return nil
}

func (f *fakeEngine) newCtrLocked(name string) (*fakeCtr, bool) {
	if f.lookupLocked(name) != nil {
		return nil, false
	}
	f.nextID++
	c := &fakeCtr{ID: fmt.Sprintf("%064d", f.nextID), Name: name, Labels: map[string]string{}, Created: time.Now(), Ports: map[string]int{}, Files: map[string]string{}}
	f.ctrs[c.ID] = c
	return c, true
}

func fail(w http.ResponseWriter, code int, msg string) {
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"message": msg})
}

func mux(w io.Writer, stream byte, s string) {
	var h [8]byte
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(s)))
	w.Write(h[:])
	io.WriteString(w, s)
}

func (f *fakeEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.notBacon {
		w.Header().Set("Server", "Docker/27.0")
	} else {
		w.Header().Set("Server", "bacon/test")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	path, q := r.URL.Path, r.URL.Query()
	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case path == "/_ping":
		io.WriteString(w, "OK")
	case r.Method == "GET" && parts[0] == "images" && parts[len(parts)-1] == "json":
		ref := strings.Join(parts[1:len(parts)-1], "/")
		id, ok := f.images[ref]
		if !ok {
			fail(w, 404, "No such image: "+ref)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"Id": id})
	case path == "/images/create":
		ref := q.Get("fromImage")
		f.pulls++
		if ref == "missing" {
			io.WriteString(w, `{"status":"Pulling"}`+"\n"+`{"error":"not found"}`+"\n")
			return
		}
		f.images[ref] = "sha256:" + ref
		io.WriteString(w, `{"status":"done"}`+"\n")
	case path == "/containers/create":
		var cfg struct {
			Env    []string
			Labels map[string]string
		}
		json.NewDecoder(r.Body).Decode(&cfg)
		c, ok := f.newCtrLocked(q.Get("name"))
		if !ok {
			fail(w, 409, "Conflict. The container name is already in use.")
			return
		}
		c.Labels, c.Env, c.Output = cfg.Labels, cfg.Env, f.output
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]string{"Id": c.ID})
	case path == "/containers/json":
		var filters map[string][]string
		json.Unmarshal([]byte(q.Get("filters")), &filters)
		out := []map[string]any{}
		for _, c := range f.ctrs {
			ok := true
			for _, l := range filters["label"] {
				k, v, hasV := strings.Cut(l, "=")
				got, has := c.Labels[k]
				ok = ok && has && (!hasV || got == v)
			}
			if ok {
				out = append(out, map[string]any{"Id": c.ID, "Labels": c.Labels})
			}
		}
		json.NewEncoder(w).Encode(out)
	case parts[0] == "containers" && len(parts) >= 2:
		c := f.lookupLocked(parts[1])
		if c == nil {
			fail(w, 404, "No such container: "+parts[1])
			return
		}
		op := ""
		if len(parts) > 2 {
			op = parts[2]
		}
		switch {
		case r.Method == "DELETE" && op == "":
			delete(f.ctrs, c.ID)
			w.WriteHeader(204)
		case op == "start":
			c.Running = true
			w.WriteHeader(204)
		case op == "json":
			ports := map[string]any{}
			for k, p := range c.Ports {
				ports[k] = []map[string]string{{"HostIp": "127.0.0.1", "HostPort": fmt.Sprint(p)}}
			}
			json.NewEncoder(w).Encode(map[string]any{
				"Id": c.ID, "Name": "/" + c.Name, "Created": c.Created.Format(time.RFC3339Nano),
				"State": map[string]any{"Running": c.Running}, "NetworkSettings": map[string]any{"Ports": ports},
			})
		case op == "rename":
			if o := f.lookupLocked(q.Get("name")); o != nil && o != c {
				fail(w, 409, "name already in use")
				return
			}
			c.Name = q.Get("name")
			w.WriteHeader(204)
		case op == "fork":
			if !c.Running {
				fail(w, 409, "Container is not running")
				return
			}
			var req struct {
				Labels     map[string]string
				HostConfig struct {
					PortBindings map[string]any
				}
			}
			json.NewDecoder(r.Body).Decode(&req)
			n, ok := f.newCtrLocked(q.Get("name"))
			if !ok {
				fail(w, 409, "Conflict.")
				return
			}
			n.Running, n.ForkedOf, n.Output, n.Env = true, c.ID, c.Output, c.Env
			for k, v := range c.Labels {
				n.Labels[k] = v
			}
			for k, v := range req.Labels {
				n.Labels[k] = v
			}
			for k, v := range c.Files {
				n.Files[k] = v
			}
			var ports []map[string]any
			for k := range req.HostConfig.PortBindings {
				f.nextPrt++
				n.Ports[k] = f.nextPrt
				p, proto, _ := strings.Cut(k, "/")
				var pn int
				fmt.Sscan(p, &pn)
				ports = append(ports, map[string]any{"IP": "127.0.0.1", "PrivatePort": pn, "PublicPort": f.nextPrt, "Type": proto})
			}
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]any{"Id": n.ID, "Name": n.Name, "Ports": ports})
		case op == "exec":
			var cfg struct{ Cmd []string }
			json.NewDecoder(r.Body).Decode(&cfg)
			f.nextID++
			id := fmt.Sprintf("exec%d", f.nextID)
			execs.Store(id, fakeExec{c: c, cmd: cfg.Cmd})
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]string{"Id": id})
		case op == "logs":
			mux(w, 1, c.Output)
		case op == "archive" && r.Method == "PUT":
			tr := tar.NewReader(r.Body)
			for {
				h, err := tr.Next()
				if err != nil {
					break
				}
				b, _ := io.ReadAll(tr)
				c.Files[strings.TrimSuffix(q.Get("path"), "/")+"/"+h.Name] = string(b)
			}
			w.WriteHeader(200)
		default:
			fail(w, 404, "page not found")
		}
	case parts[0] == "exec" && len(parts) == 3:
		v, ok := execs.Load(parts[1])
		if !ok {
			fail(w, 404, "no such exec")
			return
		}
		e := v.(fakeExec)
		switch parts[2] {
		case "start":
			code, out := 0, ""
			if f.exec != nil {
				code, out = f.exec(e.c, e.cmd)
			}
			e.code = code
			execs.Store(parts[1], e)
			if out != "" {
				mux(w, 1, out)
			}
		case "json":
			json.NewEncoder(w).Encode(map[string]any{"Running": false, "ExitCode": e.code})
		}
	default:
		fail(w, 404, "page not found")
	}
}

type fakeExec struct {
	c    *fakeCtr
	cmd  []string
	code int
}

var execs sync.Map

func (f *fakeEngine) count(pred func(*fakeCtr) bool) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.ctrs {
		if pred(c) {
			n++
		}
	}
	return n
}

func isTemplate(c *fakeCtr) bool { return c.Labels[LabelTemplate] != "" && c.Labels[LabelFork] == "" }
