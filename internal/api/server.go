//go:build windows

package api

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shibukawa/tct/internal/image"
	"github.com/shibukawa/tct/internal/kernel"
)

const (
	APIVersion    = "1.47"
	MinAPIVersion = "1.24"
	Version       = "0.1.0-tct"
)

// Server is the HTTP front end.
type Server struct {
	D   *Daemon
	mux *http.ServeMux
}

func NewServer(d *Daemon) *Server {
	s := &Server{D: d, mux: http.NewServeMux()}
	s.routes()
	return s
}

var versionPrefix = regexp.MustCompile(`^/v[0-9]+\.[0-9]+`)

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r.URL.Path = versionPrefix.ReplaceAllString(r.URL.Path, "")
	w.Header().Set("Api-Version", APIVersion)
	w.Header().Set("Ostype", "linux")
	w.Header().Set("Server", "tct/"+Version)
	if s.D.Trace != nil {
		fmt.Fprintf(s.D.Trace, "API %s %s\n", r.Method, r.URL.String())
	}
	s.mux.ServeHTTP(w, r)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	code := 500
	var ae *apiError
	if errors.As(err, &ae) {
		code = ae.code
	}
	writeJSON(w, code, map[string]string{"message": err.Error()})
}

func qbool(r *http.Request, k string) bool {
	v := r.URL.Query().Get(k)
	return v == "1" || v == "true" || v == "True"
}

func (s *Server) routes() {
	m := s.mux
	m.HandleFunc("GET /_ping", s.ping)
	m.HandleFunc("HEAD /_ping", s.ping)
	m.HandleFunc("GET /version", s.version)
	m.HandleFunc("GET /info", s.info)
	m.HandleFunc("GET /events", s.eventsH)

	m.HandleFunc("GET /images/json", s.imagesList)
	m.HandleFunc("POST /images/create", s.imagesCreate)
	m.HandleFunc("GET /images/{name...}", s.imageGet)
	m.HandleFunc("DELETE /images/{name...}", s.imageDelete)
	m.HandleFunc("POST /images/{name...}", s.imagePost)

	m.HandleFunc("POST /containers/create", s.containerCreate)
	m.HandleFunc("GET /containers/json", s.containersList)
	m.HandleFunc("POST /containers/prune", s.containersPrune)
	m.HandleFunc("GET /containers/{id}/json", s.containerInspect)
	m.HandleFunc("POST /containers/{id}/start", s.containerStart)
	m.HandleFunc("POST /containers/{id}/stop", s.containerStop)
	m.HandleFunc("POST /containers/{id}/restart", s.containerRestart)
	m.HandleFunc("POST /containers/{id}/kill", s.containerKill)
	m.HandleFunc("POST /containers/{id}/wait", s.containerWait)
	m.HandleFunc("POST /containers/{id}/attach", s.containerAttach)
	m.HandleFunc("POST /containers/{id}/resize", s.containerResize)
	m.HandleFunc("POST /containers/{id}/rename", s.containerRename)
	m.HandleFunc("GET /containers/{id}/logs", s.containerLogs)
	m.HandleFunc("GET /containers/{id}/top", s.containerTop)
	m.HandleFunc("GET /containers/{id}/stats", s.containerStats)
	m.HandleFunc("DELETE /containers/{id}", s.containerDelete)
	m.HandleFunc("POST /containers/{id}/exec", s.execCreate)
	m.HandleFunc("POST /containers/{id}/fork", s.containerFork)
	m.HandleFunc("POST /exec/{id}/start", s.execStart)
	m.HandleFunc("POST /exec/{id}/resize", s.execResize)
	m.HandleFunc("GET /exec/{id}/json", s.execInspect)

	m.HandleFunc("GET /volumes", s.volumesList)
	m.HandleFunc("POST /volumes/create", s.volumeCreate)
	m.HandleFunc("GET /volumes/{name}", s.volumeInspect)
	m.HandleFunc("DELETE /volumes/{name}", s.volumeDelete)
	s.buildRoutes()
	m.HandleFunc("GET /networks", s.networksList)
	m.HandleFunc("GET /networks/{id}", s.networkInspect)
	m.HandleFunc("POST /networks/create", s.networkCreate)
	m.HandleFunc("DELETE /networks/{id}", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	m.HandleFunc("POST /networks/{id}/connect", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	m.HandleFunc("POST /networks/{id}/disconnect", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 404, map[string]string{"message": "page not found: " + r.Method + " " + r.URL.Path})
	})
}

func (s *Server) ping(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Builder-Version", "2")
	w.Header().Set("Docker-Experimental", "false")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if r.Method == "HEAD" {
		w.WriteHeader(200)
		return
	}
	io.WriteString(w, "OK")
}

func (s *Server) version(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{
		"Platform":      map[string]string{"Name": "tct"},
		"Version":       Version,
		"ApiVersion":    APIVersion,
		"MinAPIVersion": MinAPIVersion,
		"GitCommit":     "tct",
		"GoVersion":     runtime.Version(),
		"Os":            "linux",
		"Arch":          image.Arch,
		"KernelVersion": "6.12.0-tct",
		"BuildTime":     time.Now().Format(time.RFC3339),
		"Components": []map[string]any{{
			"Name": "Engine", "Version": Version,
			"Details": map[string]string{"ApiVersion": APIVersion, "MinAPIVersion": MinAPIVersion, "Os": "linux", "Arch": image.Arch},
		}},
	})
}

func (s *Server) info(w http.ResponseWriter, r *http.Request) {
	cs := s.D.list()
	running, stopped := 0, 0
	for _, c := range cs {
		c.mu.Lock()
		if c.state == "running" {
			running++
		} else {
			stopped++
		}
		c.mu.Unlock()
	}
	ims, _ := s.D.Store.Visible()
	host, _ := os.Hostname()
	writeJSON(w, 200, map[string]any{
		"ID": "tct", "Containers": len(cs), "ContainersRunning": running, "ContainersPaused": 0,
		"ContainersStopped": stopped, "Images": len(ims), "Driver": "tct-layers",
		"DriverStatus": [][2]string{}, "MemoryLimit": true, "SwapLimit": false,
		"CpuCfsPeriod": false, "CpuCfsQuota": false, "IPv4Forwarding": true,
		"Debug": false, "NFd": 0, "NGoroutines": runtime.NumGoroutine(),
		"SystemTime": time.Now().Format(time.RFC3339Nano), "LoggingDriver": "json-file",
		"CgroupDriver": "none", "CgroupVersion": "2", "NEventsListener": 0,
		"KernelVersion": "6.12.0-tct", "OperatingSystem": "tct (Linux syscall emulation on Windows Hypervisor Platform)",
		"OSVersion": "", "OSType": "linux", "Architecture": map[string]string{"arm64": "aarch64", "amd64": "x86_64"}[image.Arch],
		"IndexServerAddress": "https://index.docker.io/v1/", "NCPU": runtime.NumCPU(),
		"MemTotal": 8 << 30, "DockerRootDir": s.D.Store.Root, "Name": host,
		"ServerVersion": Version, "Labels": []string{}, "ExperimentalBuild": false,
		"SecurityOptions": []string{}, "Runtimes": map[string]any{"tct": map[string]string{"path": "tct"}},
		"DefaultRuntime": "tct", "Swarm": map[string]any{"LocalNodeState": "inactive"},
		"Plugins":        map[string]any{"Volume": []string{"local"}, "Network": []string{"bridge"}, "Log": []string{"json-file"}},
		"RegistryConfig": map[string]any{"IndexConfigs": map[string]any{}, "InsecureRegistryCIDRs": []string{}},
	})
}

func (s *Server) eventsH(w http.ResponseWriter, r *http.Request) {
	ch := make(chan map[string]any, 64)
	s.D.events.mu.Lock()
	s.D.events.subs[ch] = struct{}{}
	s.D.events.mu.Unlock()
	defer func() {
		s.D.events.mu.Lock()
		delete(s.D.events.subs, ch)
		s.D.events.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fl, _ := w.(http.Flusher)
	if fl != nil {
		fl.Flush()
	}
	enc := json.NewEncoder(w)
	for {
		select {
		case ev := <-ch:
			enc.Encode(ev)
			if fl != nil {
				fl.Flush()
			}
		case <-r.Context().Done():
			return
		}
	}
}

// ---- images ----

func imageSummary(im *image.Image) map[string]any {
	tags := []string{}
	for _, n := range im.Names {
		tags = append(tags, image.ShortName(n))
	}
	digests := []string{}
	for _, n := range im.Names {
		if im.Digest == "" {
			break
		}
		ref := image.ParseRef(n)
		ref.Tag, ref.Digest = "", im.Digest
		digests = append(digests, image.ShortName(ref.String()))
		break
	}
	created := im.Created.Unix()
	if t, err := time.Parse(time.RFC3339Nano, im.Config.Created); err == nil {
		created = t.Unix()
	}
	return map[string]any{
		"Id": im.ID, "ParentId": "", "RepoTags": tags, "RepoDigests": digests,
		"Created": created, "Size": im.Size, "SharedSize": -1, "VirtualSize": im.Size,
		"Labels": im.Config.Config.Labels, "Containers": -1,
	}
}

func (s *Server) imagesList(w http.ResponseWriter, r *http.Request) {
	ims, err := s.D.Store.Visible()
	if err != nil {
		writeErr(w, err)
		return
	}
	var filters map[string]any
	if f := r.URL.Query().Get("filters"); f != "" {
		json.Unmarshal([]byte(f), &filters)
	}
	refs := filterValues(filters["reference"])
	dangling := filterValues(filters["dangling"])
	out := []map[string]any{}
	for _, im := range ims {
		if len(dangling) > 0 && (dangling[0] == "true" || dangling[0] == "1") != (len(im.Names) == 0) {
			continue
		}
		if len(refs) > 0 && !matchesReference(im, refs) {
			continue
		}
		out = append(out, imageSummary(im))
	}
	writeJSON(w, 200, out)
}

func (s *Server) imagesCreate(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ref := q.Get("fromImage")
	if tag := q.Get("tag"); tag != "" {
		if strings.HasPrefix(tag, "sha256:") {
			ref += "@" + tag
		} else {
			ref += ":" + tag
		}
	}
	if p := q.Get("platform"); p != "" && !strings.Contains(p, image.Arch) {
		writeErr(w, badRequest("tct only supports linux/"+image.Arch+" images"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fl, _ := w.(http.Flusher)
	enc := json.NewEncoder(w)
	var mu sync.Mutex
	send := func(v any) {
		mu.Lock()
		enc.Encode(v)
		if fl != nil {
			fl.Flush()
		}
		mu.Unlock()
	}
	r0 := image.ParseRef(ref)
	send(map[string]string{"status": "Pulling from " + r0.Repo, "id": r0.Tag})
	im, err := s.D.Store.PullWith(r.Context(), ref, image.PullOptions{Creds: registryAuth(r), Progress: func(id, status string, cur, total int64) {
		m := map[string]any{"status": status, "id": id}
		if status == "Downloading" {
			m["progressDetail"] = map[string]int64{"current": cur, "total": total}
		}
		send(m)
	}})
	if err != nil {
		send(map[string]any{"errorDetail": map[string]string{"message": err.Error()}, "error": err.Error()})
		return
	}
	send(map[string]string{"status": "Digest: " + im.Digest})
	send(map[string]string{"status": "Status: Downloaded newer image for " + image.ShortName(image.NormalizeName(ref))})
}

func (s *Server) imageGet(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if strings.HasSuffix(name, "/json") {
		name = strings.TrimSuffix(name, "/json")
		im, err := s.D.Store.Lookup(name)
		if err != nil {
			writeErr(w, notFound("No such image: "+name))
			return
		}
		sum := imageSummary(im)
		var cfg map[string]any
		json.Unmarshal(im.RawConfig, &cfg)
		out := map[string]any{
			"Id": im.ID, "RepoTags": sum["RepoTags"], "RepoDigests": sum["RepoDigests"],
			"Parent": "", "Comment": "", "Created": im.Config.Created, "DockerVersion": "",
			"Author": "", "Config": cfg["config"], "Architecture": image.Arch, "Os": "linux",
			"Size": im.Size, "VirtualSize": im.Size,
			"GraphDriver": map[string]any{"Name": "tct-layers", "Data": map[string]string{}},
			"RootFS":      map[string]any{"Type": "layers", "Layers": im.Config.RootFS.DiffIDs},
			"Metadata":    map[string]any{"LastTagTime": im.Created.Format(time.RFC3339Nano)},
		}
		writeJSON(w, 200, out)
		return
	}
	if strings.HasSuffix(name, "/history") {
		s.imageHistory(w, strings.TrimSuffix(name, "/history"))
		return
	}
	if name == "get" {
		s.imagesSave(w, r.URL.Query()["names"])
		return
	}
	if strings.HasSuffix(name, "/get") {
		s.imagesSave(w, []string{strings.TrimSuffix(name, "/get")})
		return
	}
	writeErr(w, notFound("unknown image endpoint"))
}

func (s *Server) imageDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	im, err := s.D.Store.Lookup(name)
	if err != nil {
		writeErr(w, notFound("No such image: "+name))
		return
	}
	for _, c := range s.D.list() {
		if c.Image.ID == im.ID && !qbool(r, "force") {
			writeErr(w, conflict(fmt.Sprintf("conflict: unable to remove repository reference %q (must force) - container %s is using its referenced image %s", name, c.ID[:12], strings.TrimPrefix(im.ID, "sha256:")[:12])))
			return
		}
	}
	norm := image.NormalizeName(name)
	var out []map[string]string
	var keep []string
	for _, n := range im.Names {
		if n == norm {
			out = append(out, map[string]string{"Untagged": image.ShortName(n)})
		} else {
			keep = append(keep, n)
		}
	}
	if len(out) > 0 && len(keep) > 0 {
		im.Names = keep
		s.D.Store.SetNames(im)
	} else {
		s.D.Store.Remove(im.ID)
		out = append(out, map[string]string{"Deleted": im.ID})
	}
	writeJSON(w, 200, out)
}

func (s *Server) imagePost(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	switch {
	case name == "load":
		s.imagesLoad(w, r)
	case name == "prune":
		s.imagesPrune(w, r)
	case strings.HasSuffix(name, "/tag"):
		s.imageTag(w, r, strings.TrimSuffix(name, "/tag"))
	case strings.HasSuffix(name, "/push"):
		s.imagePush(w, r, strings.TrimSuffix(name, "/push"))
	default:
		writeErr(w, &apiError{501, "not implemented: POST /images/" + name})
	}
}

// ---- containers ----

func (s *Server) containerCreate(w http.ResponseWriter, r *http.Request) {
	var req CreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, badRequest(err.Error()))
		return
	}
	if p := r.URL.Query().Get("platform"); p != "" && !strings.Contains(p, image.Arch) {
		writeErr(w, badRequest("tct only supports linux/"+image.Arch))
		return
	}
	c, err := s.D.Create(r.URL.Query().Get("name"), req.ContainerConfig, req.HostConfig)
	if err != nil {
		writeErr(w, err)
		return
	}
	if cs := req.HostConfig.ConsoleSize; cs[0] > 0 {
		c.rows, c.cols = uint16(cs[0]), uint16(cs[1])
	}
	writeJSON(w, 201, map[string]any{"Id": c.ID, "Warnings": []string{}})
}

// containerFork copies a running container (tct extension).
func (s *Server) containerFork(w http.ResponseWriter, r *http.Request) {
	src := s.ctr(w, r)
	if src == nil {
		return
	}
	var req ForkRequest
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
			writeErr(w, badRequest(err.Error()))
			return
		}
	}
	c, err := s.D.Fork(src, r.URL.Query().Get("name"), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 201, map[string]any{"Id": c.ID, "Name": c.Name, "Ports": c.ports(), "Warnings": []string{}})
}

func (s *Server) ctr(w http.ResponseWriter, r *http.Request) *Ctr {
	c, err := s.D.Lookup(r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return nil
	}
	return c
}

func cmdString(c *Ctr) string {
	argv := c.argv()
	return strings.Join(argv, " ")
}

func (c *Ctr) argv() []string {
	ep := c.Image.Config.Config.Entrypoint
	if c.Config.Entrypoint != nil {
		ep = c.Config.Entrypoint
	}
	cmd := c.Image.Config.Config.Cmd
	if len(c.Config.Cmd) > 0 || c.Config.Entrypoint != nil {
		cmd = c.Config.Cmd
	}
	return append(append([]string{}, ep...), cmd...)
}

func (c *Ctr) ports() []map[string]any {
	out := []map[string]any{}
	addrs := c.publishedAddrs()
	for port, binds := range c.Host.PortBindings {
		p, proto, _ := strings.Cut(port, "/")
		if proto == "" {
			proto = "tcp"
		}
		pn, _ := strconv.Atoi(p)
		for _, b := range binds {
			ip, hp := hostPort(addrs, pn, b)
			out = append(out, map[string]any{"IP": ip, "PrivatePort": pn, "PublicPort": hp, "Type": proto})
		}
	}
	return out
}

func (s *Server) containersList(w http.ResponseWriter, r *http.Request) {
	all := qbool(r, "all")
	var filters map[string][]string
	if f := r.URL.Query().Get("filters"); f != "" {
		json.Unmarshal([]byte(f), &filters)
	}
	out := []map[string]any{}
	for _, c := range s.D.list() {
		c.mu.Lock()
		state := c.state
		c.mu.Unlock()
		if !all && state != "running" {
			continue
		}
		if !matchFilters(c, state, filters) {
			continue
		}
		labels := c.Config.Labels
		if labels == nil {
			labels = map[string]string{}
		}
		out = append(out, map[string]any{
			"Id": c.ID, "Names": []string{"/" + c.Name}, "Image": c.Config.Image, "ImageID": c.Image.ID,
			"Command": cmdString(c), "Created": c.Created.Unix(), "Ports": c.ports(), "Labels": labels,
			"State": state, "Status": c.statusString(),
			"HostConfig":      map[string]string{"NetworkMode": "bridge"},
			"NetworkSettings": map[string]any{"Networks": map[string]any{"bridge": map[string]string{"IPAddress": "10.89.0.2"}}},
			"Mounts":          []any{},
		})
	}
	writeJSON(w, 200, out)
}

func matchFilters(c *Ctr, state string, f map[string][]string) bool {
	for k, vals := range f {
		ok := false
		for _, v := range vals {
			switch k {
			case "status":
				ok = ok || v == state
			case "name":
				ok = ok || strings.Contains(c.Name, strings.TrimPrefix(v, "/"))
			case "id":
				ok = ok || strings.HasPrefix(c.ID, v)
			case "label":
				lk, lv, hasV := strings.Cut(v, "=")
				cv, exists := c.Config.Labels[lk]
				ok = ok || exists && (!hasV || cv == lv)
			default:
				ok = true
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

func (s *Server) containersPrune(w http.ResponseWriter, r *http.Request) {
	var deleted []string
	for _, c := range s.D.list() {
		c.mu.Lock()
		st := c.state
		c.mu.Unlock()
		if st != "running" {
			s.D.Remove(c, false)
			deleted = append(deleted, c.ID)
		}
	}
	writeJSON(w, 200, map[string]any{"ContainersDeleted": deleted, "SpaceReclaimed": 0})
}

func (s *Server) containerInspect(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	c.mu.Lock()
	state := map[string]any{
		"Status": c.state, "Running": c.state == "running", "Paused": false, "Restarting": false,
		"OOMKilled": false, "Dead": false, "Pid": 0, "ExitCode": c.exitCode, "Error": c.errMsg,
		"StartedAt": fmtTime(c.startedAt), "FinishedAt": fmtTime(c.finishedAt),
	}
	if c.state == "running" {
		state["Pid"] = c.pid
	}
	c.mu.Unlock()
	argv := c.argv()
	path, args := "", []string{}
	if len(argv) > 0 {
		path, args = argv[0], argv[1:]
	}
	cfg := c.Config
	cfgOut := map[string]any{
		"Hostname": c.ID[:12], "User": cfg.User, "AttachStdin": cfg.AttachStdin, "AttachStdout": cfg.AttachStdout,
		"AttachStderr": cfg.AttachStderr, "Tty": cfg.Tty, "OpenStdin": cfg.OpenStdin, "StdinOnce": cfg.StdinOnce,
		"Env": append(append([]string{}, c.Image.Config.Config.Env...), cfg.Env...), "Cmd": cfg.Cmd,
		"Image": cfg.Image, "WorkingDir": cfg.WorkingDir, "Entrypoint": cfg.Entrypoint, "Labels": cfg.Labels,
	}
	if cfg.Hostname != "" {
		cfgOut["Hostname"] = cfg.Hostname
	}
	portsOut := map[string]any{}
	addrs := c.publishedAddrs()
	for port, binds := range c.Host.PortBindings {
		pn, _ := strconv.Atoi(strings.Split(port, "/")[0])
		out := make([]PortBinding, 0, len(binds))
		for _, b := range binds {
			ip, hp := hostPort(addrs, pn, b)
			out = append(out, PortBinding{HostIP: ip, HostPort: strconv.Itoa(hp)})
		}
		portsOut[port] = out
	}
	writeJSON(w, 200, map[string]any{
		"Id": c.ID, "Created": c.Created.Format(time.RFC3339Nano), "Path": path, "Args": args,
		"State": state, "Image": c.Image.ID, "Name": "/" + c.Name, "RestartCount": c.restarts,
		"Driver": "tct-layers", "Platform": "linux", "HostConfig": c.Host, "Config": cfgOut,
		"Mounts": []any{}, "LogPath": "",
		"NetworkSettings": map[string]any{
			"IPAddress": "10.89.0.2", "Gateway": "10.89.255.254", "Ports": portsOut,
			"Networks": map[string]any{"bridge": map[string]string{"IPAddress": "10.89.0.2", "Gateway": "10.89.255.254"}},
		},
	})
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return "0001-01-01T00:00:00Z"
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func (s *Server) containerStart(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	c.mu.Lock()
	running := c.state == "running"
	c.mu.Unlock()
	if running {
		w.WriteHeader(304)
		return
	}
	if err := c.Start(); err != nil {
		if c.Host.AutoRemove {
			c.d.Remove(c, false) // "docker run --rm" waits for this
		}
		writeErr(w, err)
		return
	}
	w.WriteHeader(204)
}

func stopTimeout(r *http.Request, c *Ctr) time.Duration {
	if t := r.URL.Query().Get("t"); t != "" {
		if n, err := strconv.Atoi(t); err == nil {
			return time.Duration(n) * time.Second
		}
	}
	if c.Config.StopTimeout != nil {
		return time.Duration(*c.Config.StopTimeout) * time.Second
	}
	return 10 * time.Second
}

func (s *Server) containerStop(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	c.mu.Lock()
	running := c.state == "running"
	c.mu.Unlock()
	if !running {
		w.WriteHeader(304)
		return
	}
	c.Stop(stopTimeout(r, c), kernel.SignalNumber(r.URL.Query().Get("signal")))
	w.WriteHeader(204)
}

func (s *Server) containerRestart(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	c.Stop(stopTimeout(r, c), 0)
	if err := c.Start(); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(204)
}

func (s *Server) containerKill(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	sig := kernel.SignalNumber(r.URL.Query().Get("signal"))
	if sig == 0 {
		sig = 9
	}
	if err := c.Kill(sig); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(204)
}

func (s *Server) containerWait(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	cond := r.URL.Query().Get("condition")
	c.mu.Lock()
	exitCh, state := c.exitCh, c.state
	c.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	switch cond {
	case "removed":
		select {
		case <-c.removed:
		case <-r.Context().Done():
			return
		}
	case "next-exit":
		select {
		case <-exitCh:
		case <-r.Context().Done():
			return
		}
	default: // not-running
		if state == "running" || state == "created" {
			select {
			case <-exitCh:
			case <-r.Context().Done():
				return
			}
		}
	}
	c.mu.Lock()
	code := c.exitCode
	c.mu.Unlock()
	json.NewEncoder(w).Encode(map[string]any{"StatusCode": code, "Error": nil})
}

// hijack upgrades the connection to a raw stream.
func hijack(w http.ResponseWriter, r *http.Request, tty bool) (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijack unsupported")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, nil, err
	}
	ct := "application/vnd.docker.multiplexed-stream"
	if tty {
		ct = "application/vnd.docker.raw-stream"
	}
	if r.Header.Get("Upgrade") != "" {
		fmt.Fprintf(rw, "HTTP/1.1 101 UPGRADED\r\nContent-Type: %s\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n", ct)
	} else {
		fmt.Fprintf(rw, "HTTP/1.1 200 OK\r\nContent-Type: %s\r\n\r\n", ct)
	}
	rw.Flush()
	return conn, rw, nil
}

// muxWriter frames output for non-TTY streams.
type muxWriter struct {
	mu     *sync.Mutex
	w      io.Writer
	stream byte
	raw    bool
}

func (m muxWriter) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.raw {
		return m.w.Write(p)
	}
	var h [8]byte
	h[0] = m.stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(p)))
	if _, err := m.w.Write(h[:]); err != nil {
		return 0, err
	}
	return m.w.Write(p)
}

type closeWriter interface{ CloseWrite() error }

func (s *Server) containerAttach(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	tty := c.Config.Tty
	conn, rw, err := hijack(w, r, tty)
	if err != nil {
		return
	}
	defer conn.Close()
	var wmu sync.Mutex
	stdout := muxWriter{&wmu, conn, 1, tty}
	stderr := muxWriter{&wmu, conn, 2, tty}
	wantOut, wantErr := qbool(r, "stdout"), qbool(r, "stderr")
	if !r.URL.Query().Has("stdout") && !r.URL.Query().Has("stderr") {
		wantOut, wantErr = true, true
	}
	// Output: replay logs if requested, then follow until exit.
	past, ch := c.out.follow()
	defer c.out.unfollow(ch)
	if qbool(r, "logs") {
		for _, e := range past {
			writeEntry(e, stdout, stderr, wantOut, wantErr)
		}
	}
	// Stdin.
	if qbool(r, "stdin") && c.Config.OpenStdin {
		go func() {
			for {
				c.mu.Lock()
				sw := c.stdinW
				st := c.state
				c.mu.Unlock()
				if sw != nil || st == "exited" {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			c.mu.Lock()
			sw := c.stdinW
			c.mu.Unlock()
			if sw == nil {
				return
			}
			io.Copy(sw, rw)
			if c.Config.StdinOnce {
				sw.Close()
			}
		}()
	}
	// Wait for the container to start, then stream until it exits.
	for {
		c.mu.Lock()
		st, exitCh := c.state, c.exitCh
		c.mu.Unlock()
		if st == "running" || st == "exited" || st == "removing" {
			for {
				select {
				case e := <-ch:
					writeEntry(e, stdout, stderr, wantOut, wantErr)
					continue
				case <-exitCh:
				}
				break
			}
			// Drain what's left.
			for {
				select {
				case e := <-ch:
					writeEntry(e, stdout, stderr, wantOut, wantErr)
					continue
				default:
				}
				break
			}
			if cw, ok := conn.(closeWriter); ok {
				cw.CloseWrite()
			}
			return
		}
		select {
		case e := <-ch:
			writeEntry(e, stdout, stderr, wantOut, wantErr)
		case <-time.After(20 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
	}
}

func writeEntry(e logEntry, stdout, stderr io.Writer, wantOut, wantErr bool) {
	if e.stream == 2 {
		if wantErr {
			stderr.Write(e.data)
		}
	} else if wantOut {
		stdout.Write(e.data)
	}
}

func (s *Server) containerResize(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	h, _ := strconv.Atoi(r.URL.Query().Get("h"))
	wd, _ := strconv.Atoi(r.URL.Query().Get("w"))
	c.Resize(uint16(h), uint16(wd))
	w.WriteHeader(200)
}

func (s *Server) containerRename(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	name := strings.TrimPrefix(r.URL.Query().Get("name"), "/")
	s.D.mu.Lock()
	if o := s.D.byNameLocked(name); o != nil && o != c {
		s.D.mu.Unlock()
		writeErr(w, conflict("name already in use"))
		return
	}
	c.Name = name
	s.D.mu.Unlock()
	w.WriteHeader(204)
}

func (s *Server) containerLogs(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	follow := qbool(r, "follow")
	wantOut, wantErr := qbool(r, "stdout"), qbool(r, "stderr")
	tail := -1
	if t := r.URL.Query().Get("tail"); t != "" && t != "all" {
		tail, _ = strconv.Atoi(t)
	}
	tty := c.Config.Tty
	w.Header().Set("Content-Type", "application/vnd.docker.multiplexed-stream")
	if tty {
		w.Header().Set("Content-Type", "application/vnd.docker.raw-stream")
	}
	w.WriteHeader(200)
	fl, _ := w.(http.Flusher)
	var mu sync.Mutex
	flushW := writerFunc(func(p []byte) (int, error) {
		n, err := w.Write(p)
		if fl != nil {
			fl.Flush()
		}
		return n, err
	})
	stdout := muxWriter{&mu, flushW, 1, tty}
	stderr := muxWriter{&mu, flushW, 2, tty}
	past, ch := c.out.follow()
	defer c.out.unfollow(ch)
	if tail >= 0 {
		past = tailLines(past, tail)
	}
	for _, e := range past {
		writeEntry(e, stdout, stderr, wantOut, wantErr)
	}
	if !follow {
		return
	}
	c.mu.Lock()
	exitCh, st := c.exitCh, c.state
	c.mu.Unlock()
	if st != "running" {
		return
	}
	for {
		select {
		case e := <-ch:
			writeEntry(e, stdout, stderr, wantOut, wantErr)
		case <-exitCh:
			return
		case <-r.Context().Done():
			return
		}
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func tailLines(es []logEntry, n int) []logEntry {
	count := 0
	for i := len(es) - 1; i >= 0; i-- {
		count += strings.Count(string(es[i].data), "\n")
		if count > n {
			return es[i+1:]
		}
	}
	return es
}

func (s *Server) containerTop(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	c.mu.Lock()
	rt := c.rt
	running := c.state == "running"
	c.mu.Unlock()
	var ps []kernel.ProcInfo
	var err error
	if running {
		ps, err = rt.Processes()
	}
	if !running || err != nil {
		writeErr(w, conflict("container is not running"))
		return
	}
	var rows [][]string
	for _, p := range ps {
		rows = append(rows, []string{strconv.Itoa(int(p.UID)), strconv.Itoa(p.PID), strconv.Itoa(p.PPID), "0", "", "?", "00:00:00", p.Cmd})
	}
	writeJSON(w, 200, map[string]any{"Titles": []string{"UID", "PID", "PPID", "C", "STIME", "TTY", "TIME", "CMD"}, "Processes": rows})
}

func (s *Server) containerStats(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	stream := !r.URL.Query().Has("stream") || qbool(r, "stream")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	enc := json.NewEncoder(w)
	fl, _ := w.(http.Flusher)
	for {
		c.mu.Lock()
		var used, limit uint64
		rt, running := c.rt, c.state == "running"
		c.mu.Unlock()
		if running {
			if m, err := rt.Mem(); err == nil {
				used, limit = m.Used, m.Limit
			}
		}
		enc.Encode(map[string]any{
			"read": time.Now().Format(time.RFC3339Nano), "name": "/" + c.Name, "id": c.ID,
			"memory_stats": map[string]any{"usage": used, "limit": limit, "stats": map[string]any{}},
			"cpu_stats":    map[string]any{"cpu_usage": map[string]any{"total_usage": 0}, "system_cpu_usage": 0, "online_cpus": runtime.NumCPU()},
			"precpu_stats": map[string]any{"cpu_usage": map[string]any{"total_usage": 0}, "system_cpu_usage": 0},
			"pids_stats":   map[string]any{"current": 1},
		})
		if fl != nil {
			fl.Flush()
		}
		if !stream {
			return
		}
		select {
		case <-time.After(time.Second):
		case <-r.Context().Done():
			return
		}
	}
}

func (s *Server) containerDelete(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	if err := s.D.Remove(c, qbool(r, "force")); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(204)
}

// ---- exec ----

func (s *Server) execCreate(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	var cfg ExecConfig
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		writeErr(w, badRequest(err.Error()))
		return
	}
	if len(cfg.Cmd) == 0 {
		writeErr(w, badRequest("No exec command specified"))
		return
	}
	e, err := s.D.NewExec(c, cfg)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 201, map[string]string{"Id": e.ID})
}

func (s *Server) execStart(w http.ResponseWriter, r *http.Request) {
	e, err := s.D.LookupExec(r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	var req struct {
		Detach      bool     `json:"Detach"`
		Tty         bool     `json:"Tty"`
		ConsoleSize *[2]uint `json:"ConsoleSize"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	var rows, cols uint16 = 24, 80
	if cs := req.ConsoleSize; cs != nil && cs[0] > 0 {
		rows, cols = uint16(cs[0]), uint16(cs[1])
	} else if cs := e.Config.ConsoleSize; cs != nil && cs[0] > 0 {
		rows, cols = uint16(cs[0]), uint16(cs[1])
	}
	if req.Detach {
		if err := e.Start(nil, io.Discard, io.Discard, rows, cols); err != nil {
			writeErr(w, err)
			return
		}
		w.WriteHeader(200)
		return
	}
	tty := e.Config.Tty
	conn, rw, err := hijack(w, r, tty)
	if err != nil {
		return
	}
	defer conn.Close()
	var wmu sync.Mutex
	stdout := muxWriter{&wmu, conn, 1, tty}
	stderr := muxWriter{&wmu, conn, 2, tty}
	var stdin io.Reader
	if e.Config.AttachStdin {
		pr, pw := io.Pipe()
		go func() {
			io.Copy(pw, rw)
			pw.Close()
		}()
		stdin = pr
	}
	if err := e.Start(stdin, stdout, stderr, rows, cols); err != nil {
		stderr.Write([]byte(err.Error() + "\n"))
		return
	}
	<-e.done
	if cw, ok := conn.(closeWriter); ok {
		cw.CloseWrite()
	}
}

func (s *Server) execResize(w http.ResponseWriter, r *http.Request) {
	e, err := s.D.LookupExec(r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	h, _ := strconv.Atoi(r.URL.Query().Get("h"))
	wd, _ := strconv.Atoi(r.URL.Query().Get("w"))
	e.mu.Lock()
	p := e.proc
	e.mu.Unlock()
	if p != nil && e.Config.Tty {
		p.Resize(uint16(h), uint16(wd))
	}
	w.WriteHeader(200)
}

func (s *Server) execInspect(w http.ResponseWriter, r *http.Request) {
	e, err := s.D.LookupExec(r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var code any = nil
	if e.started && !e.running {
		code = e.exitCode
	}
	writeJSON(w, 200, map[string]any{
		"ID": e.ID, "Running": e.running, "ExitCode": code, "ContainerID": e.Ctr.ID,
		"OpenStdin": e.Config.AttachStdin, "OpenStdout": e.Config.AttachStdout, "OpenStderr": e.Config.AttachStderr,
		"Pid": e.pid, "ProcessConfig": map[string]any{"tty": e.Config.Tty, "entrypoint": e.Config.Cmd[0], "arguments": e.Config.Cmd[1:], "user": e.Config.User},
	})
}

// ---- volumes & networks (minimal) ----

func (d *Daemon) volumePath(name string) (string, error) {
	if name == "" {
		name = newID()
	}
	p := filepath.Join(d.Store.Root, "volumes", name, "_data")
	if err := os.MkdirAll(p, 0o755); err != nil {
		return "", err
	}
	return p, nil
}

func (s *Server) volumeInfo(name string) map[string]any {
	return map[string]any{
		"Name": name, "Driver": "local", "Mountpoint": filepath.Join(s.D.Store.Root, "volumes", name, "_data"),
		"Labels": map[string]string{}, "Scope": "local", "Options": map[string]string{},
		"CreatedAt": time.Now().Format(time.RFC3339),
	}
}

func (s *Server) volumesList(w http.ResponseWriter, r *http.Request) {
	ents, _ := os.ReadDir(filepath.Join(s.D.Store.Root, "volumes"))
	vols := []map[string]any{}
	for _, e := range ents {
		if e.IsDir() {
			vols = append(vols, s.volumeInfo(e.Name()))
		}
	}
	writeJSON(w, 200, map[string]any{"Volumes": vols, "Warnings": []string{}})
}

func (s *Server) volumeCreate(w http.ResponseWriter, r *http.Request) {
	var req struct{ Name string }
	json.NewDecoder(r.Body).Decode(&req)
	if req.Name == "" {
		req.Name = newID()
	}
	if _, err := s.D.volumePath(req.Name); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 201, s.volumeInfo(req.Name))
}

func (s *Server) volumeInspect(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, err := os.Stat(filepath.Join(s.D.Store.Root, "volumes", name)); err != nil {
		writeErr(w, notFound("get "+name+": no such volume"))
		return
	}
	writeJSON(w, 200, s.volumeInfo(name))
}

func (s *Server) volumeDelete(w http.ResponseWriter, r *http.Request) {
	os.RemoveAll(filepath.Join(s.D.Store.Root, "volumes", r.PathValue("name")))
	w.WriteHeader(204)
}

func networkInfo(name string) map[string]any {
	return map[string]any{
		"Name": name, "Id": strings.Repeat("0", 64-len(name)) + hexName(name), "Created": time.Now().Format(time.RFC3339),
		"Scope": "local", "Driver": "bridge", "EnableIPv6": false, "Internal": false, "Attachable": true,
		"IPAM":       map[string]any{"Driver": "default", "Config": []map[string]string{{"Subnet": "10.89.0.0/16", "Gateway": "10.89.255.254"}}},
		"Containers": map[string]any{}, "Options": map[string]string{}, "Labels": map[string]string{},
	}
}

func hexName(s string) string {
	out := ""
	for _, c := range []byte(s) {
		out += fmt.Sprintf("%02x", c)
	}
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

func (s *Server) networksList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, []any{networkInfo("bridge"), networkInfo("host"), networkInfo("none")})
}

func (s *Server) networkInspect(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, networkInfo(r.PathValue("id")))
}

func (s *Server) networkCreate(w http.ResponseWriter, r *http.Request) {
	var req struct{ Name string }
	json.NewDecoder(r.Body).Decode(&req)
	info := networkInfo(req.Name)
	writeJSON(w, 201, map[string]any{"Id": info["Id"], "Warning": ""})
}
