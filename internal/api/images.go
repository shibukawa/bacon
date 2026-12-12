//go:build windows

package api

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/shibukawa/tct/internal/image"
)

// registryAuth decodes the X-Registry-Auth header the docker CLI sends
// (base64url JSON of its AuthConfig) into credentials for the registry it
// names. nil means anonymous.
func registryAuth(r *http.Request) image.Credentials {
	h := r.Header.Get("X-Registry-Auth")
	if h == "" {
		return nil
	}
	var b []byte
	var err error
	for _, enc := range []*base64.Encoding{base64.URLEncoding, base64.RawURLEncoding, base64.StdEncoding, base64.RawStdEncoding} {
		if b, err = enc.DecodeString(h); err == nil {
			break
		}
	}
	if err != nil {
		return nil
	}
	var a struct {
		Username      string `json:"username"`
		Password      string `json:"password"`
		Auth          string `json:"auth"` // base64 "user:password"
		IdentityToken string `json:"identitytoken"`
	}
	if json.Unmarshal(b, &a) != nil {
		return nil
	}
	if a.Username == "" && a.Auth != "" {
		if up, err := base64.StdEncoding.DecodeString(a.Auth); err == nil {
			if u, p, ok := strings.Cut(string(up), ":"); ok {
				a.Username, a.Password = u, p
			}
		}
	}
	switch {
	case a.IdentityToken != "":
		// An empty user with a secret is an OAuth refresh token.
		return func(string) (string, string, error) { return "", a.IdentityToken, nil }
	case a.Username != "":
		return func(string) (string, string, error) { return a.Username, a.Password, nil }
	}
	return nil
}

// jsonStream starts a streamed JSON message response (pull, push, load).
func jsonStream(w http.ResponseWriter) func(any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fl, _ := w.(http.Flusher)
	enc := json.NewEncoder(w)
	var mu sync.Mutex
	return func(v any) {
		mu.Lock()
		enc.Encode(v)
		if fl != nil {
			fl.Flush()
		}
		mu.Unlock()
	}
}

func streamError(err error) map[string]any {
	return map[string]any{"errorDetail": map[string]string{"message": err.Error()}, "error": err.Error()}
}

// imageTag implements POST /images/{name}/tag.
func (s *Server) imageTag(w http.ResponseWriter, r *http.Request, name string) {
	im, err := s.D.Store.Lookup(name)
	if err != nil {
		writeErr(w, notFound("No such image: "+name))
		return
	}
	repo := r.URL.Query().Get("repo")
	if repo == "" {
		writeErr(w, badRequest("repository name must have at least one component"))
		return
	}
	ref := repo
	if t := r.URL.Query().Get("tag"); t != "" {
		ref += ":" + t
	}
	if image.ParseRef(ref).Digest != "" {
		writeErr(w, badRequest("refusing to create a tag with a digest reference"))
		return
	}
	n := image.NormalizeName(ref)
	if !containsStr(im.Names, n) {
		im.Names = append(im.Names, n)
	}
	if err := s.D.Store.SetNames(im); err != nil { // also moves the name off another image
		writeErr(w, err)
		return
	}
	s.D.event("image", "tag", im.ID, map[string]string{"name": image.ShortName(n)})
	w.WriteHeader(201)
}

// imagePush implements POST /images/{name}/push.
func (s *Server) imagePush(w http.ResponseWriter, r *http.Request, name string) {
	tag := r.URL.Query().Get("tag")
	repo := image.ParseRef(name)
	var refs []string
	if tag != "" {
		refs = []string{name + ":" + tag}
	} else {
		// No tag: push every tag of the repository (docker push -a).
		ims, _ := s.D.Store.Images()
		prefix := image.NormalizeName(name)
		prefix = prefix[:strings.LastIndex(prefix, ":")+1]
		for _, im := range ims {
			for _, n := range im.Names {
				if strings.HasPrefix(n, prefix) {
					refs = append(refs, n)
				}
			}
		}
		if len(refs) == 0 {
			writeErr(w, notFound("An image does not exist locally with the tag: "+name))
			return
		}
	}
	ims := make([]*image.Image, len(refs))
	for i, ref := range refs {
		im, err := s.D.Store.Lookup(ref)
		if err != nil {
			writeErr(w, notFound("An image does not exist locally with the tag: "+image.ShortName(image.NormalizeName(ref))))
			return
		}
		ims[i] = im
	}
	auth := registryAuth(r)
	send := jsonStream(w)
	reg := repo.Registry
	if reg == "registry-1.docker.io" {
		reg = "docker.io"
	}
	send(map[string]string{"status": "The push refers to repository [" + reg + "/" + repo.Repo + "]"})
	for i, ref := range refs {
		res, err := s.D.Store.Push(r.Context(), ims[i], ref, auth, func(id, status string, cur, total int64) {
			m := map[string]any{"status": status, "id": id}
			if status == "Pushing" {
				m["progressDetail"] = map[string]int64{"current": cur, "total": total}
			}
			send(m)
		})
		if err != nil {
			send(streamError(err))
			return
		}
		send(map[string]string{"status": fmt.Sprintf("%s: digest: %s size: %d", res.Tag, res.Digest, res.Size)})
		send(map[string]any{"progressDetail": map[string]any{}, "aux": map[string]any{"Tag": res.Tag, "Digest": res.Digest, "Size": res.Size}})
		s.D.event("image", "push", image.ShortName(image.NormalizeName(ref)), nil)
	}
}

// imagesPrune implements POST /images/prune: removes untagged images (all
// unused ones with dangling=false) and then layers no image needs.
func (s *Server) imagesPrune(w http.ResponseWriter, r *http.Request) {
	all := false
	if f := r.URL.Query().Get("filters"); f != "" {
		var filters map[string]any
		json.Unmarshal([]byte(f), &filters)
		for _, v := range filterValues(filters["dangling"]) {
			if v == "false" || v == "0" {
				all = true
			}
		}
	}
	inUse := map[string]bool{}
	for _, c := range s.D.list() {
		inUse[c.Image.ID] = true
	}
	ims, err := s.D.Store.Images()
	if err != nil {
		writeErr(w, err)
		return
	}
	deleted := []map[string]string{}
	for _, im := range ims {
		if inUse[im.ID] || len(im.Names) > 0 && !all {
			continue
		}
		if s.D.Store.Remove(im.ID) == nil {
			for _, n := range im.Names {
				deleted = append(deleted, map[string]string{"Untagged": image.ShortName(n)})
			}
			deleted = append(deleted, map[string]string{"Deleted": im.ID})
			s.D.event("image", "delete", im.ID, nil)
		}
	}
	// Containers keep their image record even if it was removed (rmi -f).
	var keep []*image.Image
	for _, c := range s.D.list() {
		keep = append(keep, c.Image)
	}
	freed := s.D.Store.RemoveUnusedLayers(keep)
	writeJSON(w, 200, map[string]any{"ImagesDeleted": deleted, "SpaceReclaimed": freed})
}

// filterValues accepts both filter encodings: {"k":["v"]} and {"k":{"v":true}}.
func filterValues(v any) []string {
	var out []string
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
	case map[string]any:
		for k, b := range x {
			if b == true {
				out = append(out, k)
			}
		}
	}
	return out
}

// imageHistory implements GET /images/{name}/history from the config's
// history entries, newest first.
func (s *Server) imageHistory(w http.ResponseWriter, name string) {
	im, err := s.D.Store.Lookup(name)
	if err != nil {
		writeErr(w, notFound("No such image: "+name))
		return
	}
	var cfg struct {
		History []struct {
			Created    string `json:"created"`
			CreatedBy  string `json:"created_by"`
			Comment    string `json:"comment"`
			EmptyLayer bool   `json:"empty_layer"`
		} `json:"history"`
	}
	json.Unmarshal(im.RawConfig, &cfg)
	diffs := im.Config.RootFS.DiffIDs
	type entry struct {
		Id        string
		Created   int64
		CreatedBy string
		Tags      []string
		Size      int64
		Comment   string
	}
	var out []entry
	layer := 0
	for _, h := range cfg.History {
		e := entry{Id: "<missing>", CreatedBy: h.CreatedBy, Comment: h.Comment, Tags: []string{}}
		if t, err := time.Parse(time.RFC3339Nano, h.Created); err == nil {
			e.Created = t.Unix()
		}
		if !h.EmptyLayer && layer < len(diffs) {
			if fi, err := os.Stat(s.D.Store.LayerPath(diffs[layer])); err == nil {
				e.Size = fi.Size()
			}
			layer++
		}
		out = append(out, e)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	if len(out) > 0 {
		out[0].Id = im.ID
		for _, n := range im.Names {
			out[0].Tags = append(out[0].Tags, image.ShortName(n))
		}
	}
	if out == nil {
		out = []entry{}
	}
	writeJSON(w, 200, out)
}

// imagesSave implements GET /images/get and /images/{name}/get: a tar in
// the docker save format (manifest.json, config and one layer.tar per
// layer).
func (s *Server) imagesSave(w http.ResponseWriter, names []string) {
	var ims []*image.Image
	var tags [][]string
	for _, n := range names {
		im, err := s.D.Store.Lookup(n)
		if err != nil {
			writeErr(w, notFound("No such image: "+n))
			return
		}
		var t []string
		if norm := image.NormalizeName(n); containsStr(im.Names, norm) {
			t = []string{image.ShortName(norm)}
		}
		ims = append(ims, im)
		tags = append(tags, t)
	}
	w.Header().Set("Content-Type", "application/x-tar")
	w.WriteHeader(200)
	if err := s.D.Store.SaveTar(w, ims, tags); err != nil && s.D.Trace != nil {
		fmt.Fprintf(s.D.Trace, "image save: %v\n", err)
	}
}

// imagesLoad implements POST /images/load.
func (s *Server) imagesLoad(w http.ResponseWriter, r *http.Request) {
	// quiet only suppresses progress output, which there is none of.
	send := jsonStream(w)
	loaded, err := s.D.Store.LoadTar(r.Body)
	for _, l := range loaded {
		msg := "Loaded image ID: " + l.ID
		if l.Name != "" {
			msg = "Loaded image: " + image.ShortName(l.Name)
		}
		send(map[string]string{"stream": msg + "\n"})
		s.D.event("image", "load", l.ID, nil)
	}
	if err != nil {
		send(streamError(err))
	}
}

// matchesReference implements the images "reference" filter: a name, or a
// path.Match pattern, with or without tag ("alpine", "alpine:3*", "my/*").
func matchesReference(im *image.Image, refs []string) bool {
	for _, n := range im.Names {
		short := image.ShortName(n)
		repo := short[:strings.LastIndex(short, ":")]
		for _, ref := range refs {
			if strings.Contains(ref, "@") {
				continue
			}
			if ok, _ := path.Match(ref, short); ok {
				return true
			}
			if ok, _ := path.Match(ref, repo); ok {
				return true
			}
			if image.NormalizeName(ref) == n {
				return true
			}
		}
	}
	return false
}

func containsStr(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}
