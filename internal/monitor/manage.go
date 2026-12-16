package monitor

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/image"
)

// What the page changes: it starts, stops and removes containers, pulls and
// removes images, and removes volumes and networks. It cannot create
// containers or run programs in them, so that a page with the token still has
// less power than a client of the Engine API, which can mount any file of the
// user. The page for other machines (Viewer) changes nothing.

// ownPage reports whether a request that changes something comes from the
// page itself. Other pages cannot send the token as they cannot read it, and
// a request with an Authorization header is not sent across origins without
// asking first; this is a second check of the same thing.
func ownPage(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // not a browser
	}
	u, err := url.Parse(origin)
	return err == nil && u.Host == r.Host
}

type statusError struct {
	code int
	msg  string
}

func (e *statusError) Error() string   { return e.msg }
func (e *statusError) StatusCode() int { return e.code }

func on(r *http.Request, name string) bool {
	v := r.URL.Query().Get(name)
	return v == "1" || v == "true"
}

// act starts, stops or restarts a container. It answers when that is done.
func (s *Server) act(w http.ResponseWriter, r *http.Request, c *api.Ctr) error {
	var err error
	switch r.PathValue("action") {
	case "start":
		err = c.Start()
	case "stop":
		c.Stop(c.StopTimeout(), 0)
	case "restart":
		err = c.Restart(c.StopTimeout())
	default:
		return &statusError{404, "containers can be told to start, stop or restart"}
	}
	if err != nil {
		return err
	}
	return reply(w, c.Info())
}

// actProject starts, stops or restarts the containers of a docker compose
// project, in the order of depends_on. It answers when that is done.
func (s *Server) actProject(w http.ResponseWriter, r *http.Request) error {
	d, p := s.hub.d, r.PathValue("name")
	var err error
	switch r.PathValue("action") {
	case "start":
		err = d.StartProject(p)
	case "stop":
		err = d.StopProject(p)
	case "restart":
		err = d.RestartProject(p)
	default:
		return &statusError{404, "projects can be told to start, stop or restart"}
	}
	if err != nil {
		return err
	}
	return reply(w, map[string]string{})
}

// removeProject removes the containers and networks of a project, like
// docker compose down, and with ?volumes=1 also its volumes.
func (s *Server) removeProject(w http.ResponseWriter, r *http.Request) error {
	done, err := s.hub.d.RemoveProject(r.PathValue("name"), on(r, "volumes"))
	if err != nil {
		return err
	}
	return reply(w, done)
}

// removeContainer removes a container, a running one only with ?force=1.
func (s *Server) removeContainer(w http.ResponseWriter, r *http.Request, c *api.Ctr) error {
	if err := s.hub.d.Remove(c, on(r, "force")); err != nil {
		return err
	}
	return reply(w, map[string]string{})
}

func (s *Server) images(w http.ResponseWriter, r *http.Request) error {
	ims, err := s.hub.d.Images()
	if err != nil {
		return err
	}
	return reply(w, map[string]any{"Arch": image.Arch, "Images": ims})
}

// pullStep is a line of the answer to a pull.
type pullStep struct {
	ID      string `json:"id,omitempty"` // layer
	Status  string `json:"status,omitempty"`
	Current int64  `json:"cur,omitempty"`
	Total   int64  `json:"total,omitempty"`
	Error   string `json:"error,omitempty"`
	Done    string `json:"done,omitempty"` // ID of the image
}

// pull downloads the image ?ref= and tells how far it is, one JSON value per
// line. It has no credentials: images that need them come with docker pull.
func (s *Server) pull(w http.ResponseWriter, r *http.Request) error {
	ref := strings.TrimSpace(r.URL.Query().Get("ref"))
	if ref == "" || strings.ContainsAny(ref, " \t\r\n") {
		return &statusError{400, "the name of an image is needed, like nginx:alpine"}
	}
	l := startLines(w)
	var mu sync.Mutex // layers are downloaded at the same time
	var sent time.Time
	send := func(p pullStep, now bool) {
		mu.Lock()
		defer mu.Unlock()
		l.write(p)
		if now || time.Since(sent) > 100*time.Millisecond {
			sent = time.Now()
			l.flush()
		}
	}
	im, err := s.hub.d.Store.PullWith(r.Context(), ref, image.PullOptions{Progress: func(id, status string, cur, total int64) {
		send(pullStep{ID: id, Status: status, Current: cur, Total: total}, false)
	}})
	if err != nil {
		send(pullStep{Error: pullProblem(err)}, true)
		return nil
	}
	send(pullStep{Done: im.ID}, true)
	return nil
}

// pullProblem says why a pull failed. Registries answer "unauthorized" both
// for images that need a login and for ones that do not exist.
func pullProblem(err error) string {
	msg := err.Error()
	if strings.Contains(msg, "401 Unauthorized") {
		return "the registry has no such image for everyone: its name is wrong or it needs a login. Images that need a login come with docker login and docker pull"
	}
	return msg
}

// removeImage removes the image ?ref=, which is a name or an ID. With an ID
// the image goes with all its names. One that containers were made from
// needs ?force=1.
func (s *Server) removeImage(w http.ResponseWriter, r *http.Request) error {
	ref := r.URL.Query().Get("ref")
	if ref == "" {
		return &statusError{400, "which image?"}
	}
	done, err := s.hub.d.RemoveImage(ref, on(r, "force"))
	if err != nil {
		return err
	}
	return reply(w, done)
}

// pruneImages removes the images without a name that no container uses, and
// with ?all=1 every image that no container uses.
func (s *Server) pruneImages(w http.ResponseWriter, r *http.Request) error {
	done, freed, err := s.hub.d.PruneImages(on(r, "all"))
	if err != nil {
		return err
	}
	n := 0
	for _, d := range done {
		if d["Deleted"] != "" {
			n++
		}
	}
	return reply(w, map[string]any{"Images": n, "Freed": freed})
}

func (s *Server) volumes(w http.ResponseWriter, r *http.Request) error {
	return reply(w, map[string]any{"Volumes": s.hub.d.Volumes()})
}

func (s *Server) removeVolume(w http.ResponseWriter, r *http.Request) error {
	if err := s.hub.d.RemoveVolume(r.PathValue("name")); err != nil {
		return err
	}
	return reply(w, map[string]string{})
}

func (s *Server) networks(w http.ResponseWriter, r *http.Request) error {
	return reply(w, map[string]any{"Networks": s.hub.d.Networks()})
}

func (s *Server) removeNetwork(w http.ResponseWriter, r *http.Request) error {
	if err := s.hub.d.RemoveNetwork(r.PathValue("id")); err != nil {
		return err
	}
	return reply(w, map[string]string{})
}

// About is what the settings page says about this bacon serve.
type About struct {
	Home    string // where images, containers and volumes are
	Engine  string // address of the Engine API, like tcp://127.0.0.1:2375
	Monitor string // address of this page
	Remote  string `json:",omitempty"` // address of the page for other machines
}

// A Feature is something on this machine that the settings page turns on and
// off, like a rule in the name resolution of the system. Both methods may be
// called at any time and from several requests at once.
type Feature interface {
	Status() FeatureStatus
	// Set turns the feature on or off. It returns when that is done or was
	// refused, also by the user to whom the system showed a question.
	Set(ctx context.Context, on bool) error
}

// FeatureStatus is how the settings page shows a feature.
type FeatureStatus struct {
	Name   string // in addresses: a-z and "-"
	Title  string
	About  string // a sentence on what it does
	State  string // on, off, waiting (for the user to answer the system) or error
	Detail string `json:",omitempty"` // why it is in this state
	Admin  bool   // turning it on or off needs an administrator
	Note   string `json:",omitempty"` // what else the system asks the user when it changes
	Needs  string `json:",omitempty"` // the Name of a feature that has to be on before this one
}

// An Option is a setting of bacon serve with a value, which the settings page
// shows and changes. Options are kept for the next bacon serve.
type Option interface {
	Status() OptionStatus
	// Set changes the value; an error says why it was refused.
	Set(value string) error
}

// OptionStatus is how the settings page shows an option.
type OptionStatus struct {
	Name    string // in addresses: a-z and "-"
	Title   string
	About   string
	Kind    string // switch ("1" or "0"), text or number
	Value   string
	Hint    string `json:",omitempty"` // an example of a value, or the unit
	Applies string // when a change takes effect
	// Fixed says why the value cannot be changed here, such as a flag of
	// bacon serve that sets it.
	Fixed string `json:",omitempty"`
}

func (s *Server) settings(w http.ResponseWriter, r *http.Request) error {
	fs := []FeatureStatus{}
	for _, f := range s.Features {
		fs = append(fs, f.Status())
	}
	opts := []OptionStatus{}
	for _, o := range s.Options {
		opts = append(opts, o.Status())
	}
	return reply(w, map[string]any{
		"Version": api.Version, "OS": runtime.GOOS, "Arch": runtime.GOARCH, "ImageArch": image.Arch,
		"About": s.About, "Features": fs, "Options": opts,
	})
}

// setOption sets the option {name} to the value of the body,
// {"Value":"..."}.
func (s *Server) setOption(w http.ResponseWriter, r *http.Request) error {
	var body struct{ Value string }
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		return &statusError{400, "the body is {\"Value\": \"...\"}"}
	}
	for _, o := range s.Options {
		st := o.Status()
		if st.Name != r.PathValue("name") {
			continue
		}
		if st.Fixed != "" {
			return &statusError{409, st.Fixed}
		}
		if err := o.Set(strings.TrimSpace(body.Value)); err != nil {
			return &statusError{400, err.Error()}
		}
		return reply(w, o.Status())
	}
	return &statusError{404, "no such setting"}
}

// setFeature turns the feature {name} on with ?on=1 and off with ?on=0.
func (s *Server) setFeature(w http.ResponseWriter, r *http.Request) error {
	if v := r.URL.Query().Get("on"); v != "0" && v != "1" {
		return &statusError{400, "on=1 or on=0 is needed"}
	}
	for _, f := range s.Features {
		if f.Status().Name != r.PathValue("name") {
			continue
		}
		if err := f.Set(r.Context(), on(r, "on")); err != nil {
			return &statusError{409, err.Error()}
		}
		return reply(w, f.Status())
	}
	return &statusError{404, "no such setting"}
}
