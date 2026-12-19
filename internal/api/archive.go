package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"

	"github.com/shibukawa/bacon/internal/build"
	"github.com/shibukawa/bacon/internal/container"
)

// files copies files into or out of the container, whatever its state.
func (c *Ctr) files(f container.FilesRequest, in io.Reader, out io.Writer) error {
	c.mu.Lock()
	if c.state == "removing" {
		c.mu.Unlock()
		return conflict("container is being removed")
	}
	spec, err := c.spec()
	if err == nil {
		_, err = c.launchLocked()
	}
	sh := c.shim
	c.mu.Unlock()
	if err != nil {
		return err
	}
	var msg bytes.Buffer
	p, err := sh.Files(spec, f, in, out, &msg)
	if err != nil {
		return err
	}
	<-p.Done()
	code, err := p.Result()
	if err != nil || code == 0 {
		return err
	}
	return c.filesError(f, msg.String())
}

func (c *Ctr) filesError(f container.FilesRequest, msg string) error {
	switch {
	case msg == "ENOENT":
		return notFound(fmt.Sprintf("Could not find the file %s in container %s", f.Path, c.Name))
	case msg == "ENOTDIR" && f.Op == container.FilesPut:
		return badRequest("extraction point is not a directory")
	case msg == "ENOTDIR":
		return badRequest(f.Path + ": not a directory")
	case strings.HasSuffix(msg, "EROFS"):
		return &apiError{403, "the destination is mounted read-only"}
	}
	return &apiError{500, msg}
}

// archiveStat is HEAD /containers/{id}/archive.
func (s *Server) archiveStat(w http.ResponseWriter, r *http.Request) {
	if c := s.ctr(w, r); c != nil && s.writeFileStat(w, r, c) {
		w.WriteHeader(200)
	}
}

// writeFileStat sets the header that describes the file, or writes an error.
func (s *Server) writeFileStat(w http.ResponseWriter, r *http.Request, c *Ctr) bool {
	p := r.URL.Query().Get("path")
	if p == "" {
		writeErr(w, badRequest("missing path"))
		return false
	}
	var st bytes.Buffer
	if err := c.files(container.FilesRequest{Op: container.FilesStat, Path: p}, nil, &st); err != nil {
		writeErr(w, err)
		return false
	}
	b := bytes.TrimSpace(st.Bytes())
	// The docker command says which system it was built for.
	if strings.Contains(r.UserAgent(), "(windows)") {
		var fs container.FileStat
		if json.Unmarshal(b, &fs) == nil && fs.LinkTarget != "" {
			fs.LinkTarget = relativeTarget(p, fs.LinkTarget)
			b, _ = json.Marshal(fs)
		}
	}
	w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString(b))
	return true
}

// relativeTarget returns the absolute path target relative to the directory of
// link. The docker command for Windows does not take /x for an absolute path
// and appends it to that directory, so docker cp -L would fail.
func relativeTarget(link, target string) string {
	dir := strings.Trim(path.Dir(path.Clean("/"+link)), "/")
	up := 0
	if dir != "" {
		up = strings.Count(dir, "/") + 1
	}
	return strings.Repeat("../", up) + strings.TrimPrefix(target, "/")
}

// archiveGet is GET /containers/{id}/archive (docker cp CONTAINER:SRC DST).
func (s *Server) archiveGet(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil || !s.writeFileStat(w, r, c) {
		return
	}
	w.Header().Set("Content-Type", "application/x-tar")
	w.WriteHeader(200)
	if err := c.files(container.FilesRequest{Op: container.FilesGet, Path: r.URL.Query().Get("path")}, nil, w); err != nil {
		fmt.Fprintf(os.Stderr, "bacon: copy from container %.12s: %v\n", c.ID, err)
		panic(http.ErrAbortHandler) // the client must not take it for complete
	}
}

// archivePut is PUT /containers/{id}/archive (docker cp SRC CONTAINER:DST).
func (s *Server) archivePut(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	q := r.URL.Query()
	if q.Get("path") == "" {
		writeErr(w, badRequest("missing path"))
		return
	}
	if c.isPaused() {
		// The kernel tells the programs about new files, which it cannot
		// while their threads are stopped.
		writeErr(w, conflict(fmt.Sprintf("Container %s is paused, unpause the container before copying files into it", c.ID)))
		return
	}
	body, err := build.Decompress(r.Body)
	if err != nil {
		writeErr(w, badRequest(err.Error()))
		return
	}
	err = c.files(container.FilesRequest{
		Op: container.FilesPut, Path: q.Get("path"), KeepType: qbool(r, "noOverwriteDirNonDir"), ToUser: qbool(r, "copyUIDGID"),
	}, body, io.Discard)
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(200)
}
