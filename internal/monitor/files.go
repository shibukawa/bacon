package monitor

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/hostos"
	"github.com/shibukawa/bacon/internal/httptap"
)

// Files that services send and receive are kept while a page asks for that. A
// file stays as long as the log of its container from that time.
const (
	keptBytes = 2 << 30 // of all containers
	keptFiles = 2000
)

type keptFile struct {
	httptap.File
	by     origin
	peer   string  // service at the other end, or ""
	named  bool    // peer was looked up
	span   spanRef // of a request, see linkRequests
	linked bool    // span is known, or not looked for any more
}

func (f *keptFile) key() string { return fileKey(f.by.ID, f.ID) }

func fileKey(container string, id uint64) string {
	return fmt.Sprintf("%.12s-%d", container, id)
}

// filestore knows all files. Their contents are in the processes of the
// containers at first, and then in dir.
type filestore struct {
	wanted   atomic.Int32 // pages that ask to keep requests
	contents atomic.Int32 // and of those, to keep files with their contents
	dir      string       // with a directory for each container
	lock     *os.File     // in dir

	mu      sync.Mutex
	files   []*keptFile // oldest first
	bytes   int64
	version int64
}

const tempPrefix = "bacon-monitor-"

// open makes the directory, and deletes those of earlier servers.
func (s *filestore) open(temp string) error {
	old, _ := filepath.Glob(filepath.Join(temp, tempPrefix+"*"))
	for _, dir := range old {
		f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_RDWR, 0)
		if err != nil {
			continue // being made, or of another user
		}
		free, err := hostos.TryLock(f)
		f.Close()
		if err == nil && free {
			os.RemoveAll(dir)
		}
	}
	dir, err := os.MkdirTemp(temp, tempPrefix) // only for this user
	if err != nil {
		return err
	}
	f, err := os.Create(filepath.Join(dir, "lock"))
	if err != nil {
		return err
	}
	if _, err := hostos.TryLock(f); err != nil {
		f.Close()
		return err
	}
	s.dir, s.lock = dir, f
	return nil
}

func (s *filestore) close() {
	if s.dir != "" {
		s.lock.Close()
		os.RemoveAll(s.dir)
	}
}

func (s *filestore) dirOf(container string) string { return filepath.Join(s.dir, container) }
func (s *filestore) path(f *keptFile) string {
	return filepath.Join(s.dirOf(f.by.ID), httptap.Name(f.ID))
}

// keep is called every second for each running container.
func (s *filestore) keep(c *api.Ctr) {
	if s.dir == "" || s.wanted.Load() == 0 {
		return
	}
	if err := os.MkdirAll(s.dirOf(c.ID), 0o700); err == nil {
		c.KeepFiles(s.dirOf(c.ID), s.contents.Load() > 0)
	}
}

func (s *filestore) add(by origin, f httptap.File) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.version++
	s.files = append(s.files, &keptFile{File: f, by: by})
	s.bytes += f.Size
}

// expire deletes what is over the limits or no more in the log. start returns
// from when on there is a log of a container, or false if it is gone.
func (s *filestore) expire(start func(container string) (int64, bool)) {
	type from struct {
		at int64
		ok bool
	}
	starts := map[string]from{}
	s.mu.Lock()
	for _, f := range s.files {
		starts[f.by.ID] = from{}
	}
	s.mu.Unlock()
	for id := range starts {
		at, ok := start(id)
		starts[id] = from{at, ok}
	}
	var gone []*keptFile
	s.mu.Lock()
	n, requests, bytes := 0, 0, s.bytes
	for _, f := range s.files {
		if f.Kind == httptap.KindRequest {
			requests++
		} else {
			n++
		}
	}
	s.files = slices.DeleteFunc(s.files, func(f *keptFile) bool {
		x, known := starts[f.by.ID]
		old := known && (!x.ok || f.At < x.at)
		if f.Kind == httptap.KindRequest {
			if old = old || requests > keptRequests; old {
				requests--
			}
			return old
		}
		if old = old || bytes > keptBytes || n > keptFiles; old {
			gone = append(gone, f)
			n--
			bytes -= f.Size
		}
		return old
	})
	s.bytes = bytes
	if len(gone) > 0 {
		s.version++
	}
	s.mu.Unlock()
	for _, f := range gone {
		// The process may still write a file that went before its time. The
		// rest is deleted with the directory of the container.
		os.Remove(s.path(f))
		os.Remove(s.path(f) + ".bdf")
	}
	for id, x := range starts {
		if !x.ok {
			os.RemoveAll(s.dirOf(id))
		}
	}
}

// tidy deletes what is in the directories but not in the list, like a file that
// a process wrote after it had left the list.
func (s *filestore) tidy(age time.Duration) {
	dirs, _ := os.ReadDir(s.dir)
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		l, _ := os.ReadDir(s.dirOf(d.Name()))
		known := map[string]bool{}
		s.mu.Lock()
		for _, f := range s.files {
			if f.by.ID == d.Name() {
				known[httptap.Name(f.ID)] = true
			}
		}
		s.mu.Unlock()
		for _, e := range l {
			name, _, _ := strings.Cut(e.Name(), ".")
			if i, err := e.Info(); err == nil && !known[name] && time.Since(i.ModTime()) > age {
				os.Remove(filepath.Join(s.dirOf(d.Name()), e.Name()))
			}
		}
	}
}

func (s *filestore) find(key string) *keptFile {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.files {
		if f.key() == key {
			return f
		}
	}
	return nil
}

func (s *filestore) state() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.version
}

// name looks up the senders of new files. This is done soon, as another
// container may get the address later.
func (s *filestore) name(atlas func() *atlas) {
	s.mu.Lock()
	n := len(s.files)
	some := n > 0 && !s.files[n-1].named
	s.mu.Unlock()
	if !some {
		return
	}
	a := atlas()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.files) - 1; i >= 0 && !s.files[i].named; i-- {
		s.files[i].peer, s.files[i].named = a.service(s.files[i].From), true
	}
}

// clear deletes all files.
func (s *filestore) clear(containers []*api.Ctr) {
	s.mu.Lock()
	s.files, s.bytes = nil, 0
	s.version++
	s.mu.Unlock()
	for _, c := range containers {
		c.ForgetFiles()
		os.RemoveAll(s.dirOf(c.ID))
		os.MkdirAll(s.dirOf(c.ID), 0o700) // a container may write there now
	}
}

// onDisk returns the path of the content.
func (s *Server) onDisk(f *keptFile) (string, error) {
	path := s.files.path(f)
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	c, err := s.hub.d.Lookup(f.by.ID)
	if err != nil {
		return "", err
	}
	b, err := c.File(f.ID)
	if err != nil {
		if _, e := os.Stat(path); e == nil { // it came there meanwhile
			return path, nil
		}
		return "", err
	}
	if err := httptap.Write(path, b); err != nil {
		if _, e := os.Stat(path); e != nil {
			return "", err
		}
	}
	return path, nil
}

func (s *Server) expireFiles(ctx context.Context) {
	if s.files.dir == "" {
		return
	}
	tidied := time.Now()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		s.files.name(s.atlas)
		s.files.expire(func(id string) (int64, bool) {
			c, err := s.hub.d.Lookup(id)
			if err != nil {
				return 0, false
			}
			if t := c.LogStart(); !t.IsZero() {
				return t.UnixMilli(), true
			}
			return 0, true
		})
		if time.Since(tidied) > time.Minute {
			s.files.tidy(time.Minute)
			tidied = time.Now()
		}
	}
}

// FileView is a file in the list.
type FileView struct {
	ID       string
	At       int64 // Unix ms
	Upload   bool
	From, To string // services; From is empty if it is not a container
	Method   string
	Path     string
	Status   int
	Name     string
	Type     string
	Kind     string
	Size     int64
	Why      string `json:",omitempty"`
	Trace    string `json:",omitempty"` // ID, if its spans are known
	Span     string `json:",omitempty"` // that handled the request, if it is known
	Request  string `json:",omitempty"` // ID of the request that the file came with
	Log      string // ID of the container
}

const listedFiles = 500

func (s *Server) listFiles(w http.ResponseWriter, r *http.Request) error {
	if s.files.dir == "" {
		fail(w, 503, "there is no directory for files; see the output of bacon serve")
		return nil
	}
	q := strings.ToLower(r.URL.Query().Get("q"))
	kind, only := r.URL.Query().Get("kind"), r.URL.Query().Get("id")
	s.linkRequests()
	s.files.name(s.atlas)
	s.files.mu.Lock()
	spans := map[string]spanRef{} // of requests, by ID
	for _, f := range s.files.files {
		if f.Kind == httptap.KindRequest {
			spans[f.key()] = f.span
		}
	}
	out := struct {
		Files        []FileView
		Found, Total int
		Bytes        int64
	}{[]FileView{}, 0, len(s.files.files) - len(spans), s.files.bytes}
	for i := len(s.files.files) - 1; i >= 0; i-- {
		f := s.files.files[i]
		if f.Kind == httptap.KindRequest {
			continue
		}
		v := f.view()
		if ref := spans[v.Request]; ref.span != "" {
			v.Trace, v.Span = ref.trace, ref.span
		}
		if kind != "" && kind != v.Kind || only != "" && only != v.ID ||
			!strings.Contains(strings.ToLower(v.Name+"\n"+v.Path+"\n"+v.To), q) {
			continue
		}
		if out.Found++; len(out.Files) < listedFiles {
			out.Files = append(out.Files, v)
		}
	}
	s.files.mu.Unlock()
	// They are known once they are complete, but the time is that of the start.
	slices.SortStableFunc(out.Files, func(a, b FileView) int { return cmp.Compare(b.At, a.At) })
	for i := range out.Files {
		if t := out.Files[i].Trace; t != "" && !s.traces.has(t) {
			out.Files[i].Trace, out.Files[i].Span = "", ""
		}
	}
	return reply(w, out)
}

func (f *keptFile) view() FileView {
	v := FileView{
		ID: f.key(), At: f.At, Upload: f.Upload, To: f.by.Name, Method: f.Method, Path: f.Path, Status: f.Status,
		Name: f.Name, Type: f.Type, Kind: f.Kind, Size: f.Size, Why: f.Why, Log: f.by.ID,
	}
	v.From = f.peer
	if p := strings.Split(f.Trace, "-"); len(p) >= 4 && len(p[1]) == 32 {
		v.Trace = p[1]
	}
	if f.span.span != "" {
		v.Trace, v.Span = f.span.trace, f.span.span
	}
	if f.Exchange != 0 {
		v.Request = fileKey(f.by.ID, f.Exchange)
	}
	return v
}

// file sends the content of a file. Its type is never used: a page of a
// container must not run here.
func (s *Server) file(w http.ResponseWriter, r *http.Request) error {
	f := s.files.find(r.PathValue("id"))
	if f == nil {
		fail(w, 404, "this file was deleted with the log from that time")
		return nil
	}
	if f.Why != "" {
		fail(w, 409, "the content of this file was not kept")
		return nil
	}
	path, err := s.onDisk(f)
	if err != nil {
		return err
	}
	if r.PathValue("as") == "bdf" {
		if path, err = s.convert(r.Context(), path, f.Kind, f.Name); err != nil {
			fail(w, 422, err.Error())
			return nil
		}
	}
	b, err := os.Open(path)
	if err != nil {
		return err
	}
	defer b.Close()
	st, err := b.Stat()
	if err != nil {
		return err
	}
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", "attachment")
	h.Set("ETag", strconv.Quote(f.key()))
	http.ServeContent(w, r, "", st.ModTime(), b)
	return nil
}

func (s *Server) clearFiles(w http.ResponseWriter, r *http.Request) error {
	s.files.clear(s.hub.d.Containers())
	return reply(w, map[string]any{})
}
