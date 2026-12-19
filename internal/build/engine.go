// Package build runs image builds. The Dockerfile frontend, the LLB format
// and the client protocol come from BuildKit; the LLB operations are executed
// here: file operations directly on vfs trees and RUN steps in bacon
// containers, so neither runc nor mounts on the host are involved.
//
// Every intermediate result is a stack of uncompressed layers in the image
// store, the same representation images have.
package build

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/buildkit/session"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/vfs"
)

// Engine executes builds and owns the build cache.
type Engine struct {
	Store *image.Store
	Trace io.Writer // system calls of RUN steps, when non-nil
	// StepCommand starts a process that calls ServeStep; see step.go.
	// The default is this program with the argument "build-step".
	StepCommand []string
	// InUse returns the images that containers refer to; prune keeps them.
	InUse func() []*image.Image
	// OnImage is called after an image was stored.
	OnImage func(im *image.Image, names []string)

	sessions *session.Manager
	execSem  chan struct{}
	active   sync.RWMutex // held for reading by builds, for writing by prune

	mu      sync.Mutex
	nActive int
	stale   []string           // context layers replaced by newer ones
	hashes  map[blobKey]string // contents of files in layers
	jobs    map[string]*job
	newJobs chan struct{} // closed and replaced when a job is added

	// layerOut is where a confined build step puts the layers it makes,
	// which the engine that started it takes into the store (step.go).
	layerOut string
}

type blobKey struct {
	layer  string
	off, n int64
}

// NewEngine returns an engine that keeps its cache in the image store.
func NewEngine(store *image.Store) (*Engine, error) {
	sm, err := session.NewManager()
	if err != nil {
		return nil, err
	}
	e := &Engine{
		Store: store, sessions: sm,
		hashes: map[blobKey]string{}, jobs: map[string]*job{}, newJobs: make(chan struct{}),
		execSem: make(chan struct{}, max(1, min(4, runtime.NumCPU()/4))),
	}
	for _, d := range []string{"records", "contexts", "mounts"} {
		if err := os.MkdirAll(e.dir(d), 0o755); err != nil {
			return nil, err
		}
	}
	return e, nil
}

func (e *Engine) dir(elem ...string) string {
	return filepath.Join(append([]string{e.Store.Root, "buildcache"}, elem...)...)
}

// begin marks a build as running, so that prune keeps out.
func (e *Engine) begin() {
	e.active.RLock()
	e.mu.Lock()
	e.nActive++
	e.mu.Unlock()
}

func (e *Engine) end() {
	e.mu.Lock()
	e.nActive--
	var stale []string
	if e.nActive == 0 {
		stale, e.stale = e.stale, nil
	}
	e.mu.Unlock()
	if len(stale) > 0 {
		e.deleteLayers(stale)
	}
	e.active.RUnlock()
}

// memory is the RAM of a RUN step's VM.
func memory() uint64 {
	if n, err := strconv.Atoi(os.Getenv("BACON_BUILD_MEMORY")); err == nil && n >= 256 {
		return uint64(n) << 20
	}
	return 4 << 30
}

// ---- results ----

// ref is an immutable file tree made of layers. No layers is "scratch".
type ref struct {
	layers []string // diff IDs
}

func (r *ref) key() string { return hash("layers", r.layers...) }

func hash(kind string, parts ...string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\n", kind)
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s\n", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// tree is a ref opened for reading or as the base of a new layer.
type tree struct {
	root  *vfs.Inode
	base  *ref
	files []*os.File // layer tars and other data the tree refers to
	tmp   []string   // files to delete on close
}

// openTree builds the file tree of r. New data goes to upper ("" = memory).
func (e *Engine) openTree(r *ref, upper string) (*tree, error) {
	t := &tree{root: vfs.NewDir(vfs.NewFS(upper), 0o755), base: r}
	if err := e.applyLayers(t, r.layers); err != nil {
		t.close()
		return nil, err
	}
	return t, nil
}

func (e *Engine) applyLayers(t *tree, layers []string) error {
	for _, d := range layers {
		f, err := os.Open(e.Store.LayerPath(d))
		if err != nil {
			return err
		}
		t.files = append(t.files, f)
		if err := vfs.ApplyLayer(t.root, f); err != nil {
			return fmt.Errorf("apply layer %s: %w", d, err)
		}
	}
	return nil
}

func (t *tree) close() {
	t.root.FS.CloseFiles()
	for _, f := range t.files {
		f.Close()
	}
	for _, p := range t.tmp {
		os.Remove(p)
	}
	t.files, t.tmp = nil, nil
}

// commit stores the changes since snap as a layer on top of base. Every step
// yields a layer, even an empty one, to match the image history.
func (e *Engine) commit(base *ref, snap *vfs.Snapshot, skip func(string) bool) (*ref, error) {
	write := func(w io.Writer) error {
		tw := tar.NewWriter(w)
		if _, err := snap.WriteDiff(tw, skip); err != nil {
			return err
		}
		return tw.Close()
	}
	var id string
	var err error
	if e.layerOut != "" {
		id, err = image.AddLayerIn(e.layerOut, write)
	} else {
		id, _, err = e.Store.AddLayer(write)
	}
	if err != nil {
		return nil, fmt.Errorf("store layer: %w", err)
	}
	return &ref{layers: append(append([]string{}, base.layers...), id)}, nil
}

// lookup finds a path in a tree, following symlinks.
func (t *tree) lookup(p string) (*vfs.Inode, error) {
	return vfs.Walker{Root: t.root}.Lookup(t.root, "/"+strings.TrimPrefix(p, "/"), true)
}

// ---- cache records ----

type record struct {
	Outputs []*[]string // layers of each output; nil if the output is unused
	Created time.Time
	Step    string
}

func (e *Engine) loadRecord(key string) []*ref {
	b, err := os.ReadFile(e.dir("records", key+".json"))
	if err != nil {
		return nil
	}
	var r record
	if json.Unmarshal(b, &r) != nil {
		return nil
	}
	outs := make([]*ref, len(r.Outputs))
	for i, o := range r.Outputs {
		if o == nil {
			continue
		}
		if !e.haveLayers(*o) {
			return nil
		}
		outs[i] = &ref{layers: *o}
	}
	return outs
}

func (e *Engine) saveRecord(kind, key, step string, outs []*ref) error {
	r := record{Created: time.Now(), Step: step}
	for _, o := range outs {
		if o == nil {
			r.Outputs = append(r.Outputs, nil)
			continue
		}
		ls := append([]string{}, o.layers...)
		r.Outputs = append(r.Outputs, &ls)
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return image.WriteFile(e.dir(kind, key+".json"), b)
}

func (e *Engine) haveLayers(ids []string) bool {
	for _, d := range ids {
		if _, err := os.Stat(e.Store.LayerPath(d)); err != nil {
			return false
		}
	}
	return true
}

// ---- disk usage ----

// Usage describes an entry of the build cache.
type Usage struct {
	ID      string
	Kind    string // "step", "mount", "context", "image"
	Desc    string
	Size    int64
	Created time.Time
}

// referenced returns the layers of the images shown to users and of
// containers.
func (e *Engine) referenced() (map[string]bool, error) {
	ims, err := e.Store.Images()
	if err != nil {
		return nil, err
	}
	used := e.inUse()
	out := map[string]bool{}
	for _, im := range ims {
		if im.Hidden {
			continue
		}
		for _, d := range im.Config.RootFS.DiffIDs {
			out[d] = true
		}
	}
	// The record of a container's image may have been removed.
	for _, im := range used {
		for _, d := range im.Config.RootFS.DiffIDs {
			out[d] = true
		}
	}
	return out, nil
}

func (e *Engine) inUse() map[string]*image.Image {
	used := map[string]*image.Image{}
	if e.InUse != nil {
		for _, im := range e.InUse() {
			used[im.ID] = im
		}
	}
	return used
}

// records calls fn for each record of a kind.
func (e *Engine) records(kind string, fn func(id string, r record)) {
	ents, _ := os.ReadDir(e.dir(kind))
	for _, ent := range ents {
		id, ok := strings.CutSuffix(ent.Name(), ".json")
		if !ok {
			continue
		}
		b, err := os.ReadFile(e.dir(kind, ent.Name()))
		var r record
		if err == nil && json.Unmarshal(b, &r) == nil {
			fn(id, r)
		}
	}
}

// cacheLayers lists the layers known to the cache records and contexts.
func (e *Engine) cacheLayers() map[string]bool {
	out := map[string]bool{}
	for _, kind := range []string{"records", "contexts"} {
		e.records(kind, func(_ string, r record) {
			for _, o := range r.Outputs {
				if o != nil {
					for _, d := range *o {
						out[d] = true
					}
				}
			}
		})
	}
	return out
}

// deleteLayers removes layers that neither images nor the cache refer to.
func (e *Engine) deleteLayers(ids []string) int64 {
	keep, err := e.referenced()
	if err != nil {
		return 0
	}
	cached := e.cacheLayers()
	var freed int64
	for _, d := range ids {
		if keep[d] || cached[d] {
			continue
		}
		p := e.Store.LayerPath(d)
		if fi, err := os.Stat(p); err == nil && os.Remove(p) == nil {
			freed += fi.Size()
		}
	}
	return freed
}

func dirSize(dir string) (n int64) {
	filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// DiskUsage lists the build cache. Layers shared with images are not counted.
func (e *Engine) DiskUsage() ([]Usage, error) {
	keep, err := e.referenced()
	if err != nil {
		return nil, err
	}
	counted := map[string]bool{}
	size := func(ids []string) (n int64) {
		for _, d := range ids {
			if keep[d] || counted[d] {
				continue
			}
			counted[d] = true
			if fi, err := os.Stat(e.Store.LayerPath(d)); err == nil {
				n += fi.Size()
			}
		}
		return n
	}
	var out []Usage
	for _, k := range [][2]string{{"records", "step"}, {"contexts", "context"}} {
		e.records(k[0], func(id string, r record) {
			u := Usage{ID: id, Kind: k[1], Desc: r.Step, Created: r.Created}
			for _, o := range r.Outputs {
				if o != nil {
					u.Size += size(*o)
				}
			}
			out = append(out, u)
		})
	}
	ents, _ := os.ReadDir(e.dir("mounts"))
	for _, ent := range ents {
		dir := e.dir("mounts", ent.Name())
		u := Usage{ID: ent.Name(), Kind: "mount", Size: dirSize(dir)}
		if b, err := os.ReadFile(filepath.Join(dir, "id")); err == nil {
			u.Desc = string(b)
		}
		if fi, err := ent.Info(); err == nil {
			u.Created = fi.ModTime()
		}
		out = append(out, u)
	}
	ims, err := e.Store.Images()
	if err != nil {
		return nil, err
	}
	for _, im := range ims {
		if im.Hidden {
			out = append(out, Usage{ID: strings.TrimPrefix(im.ID, "sha256:"), Kind: "image", Size: size(im.Config.RootFS.DiffIDs), Created: im.Created})
		}
	}
	return out, nil
}

// Prune deletes the build cache and returns what was removed and the bytes
// freed. Cache mounts are kept unless all is set.
func (e *Engine) Prune(all bool) ([]Usage, int64, error) { return e.PruneMatching(all, nil) }

// PruneMatching is Prune for only the entries for which match, if not nil,
// returns true (the filters of docker builder prune).
func (e *Engine) PruneMatching(all bool, match func(Usage) bool) ([]Usage, int64, error) {
	if !e.active.TryLock() {
		return nil, 0, errors.New("a build is running")
	}
	defer e.active.Unlock()
	usage, err := e.DiskUsage()
	if err != nil {
		return nil, 0, err
	}
	inUse := e.inUse()
	layers := e.cacheLayers()
	var removed []Usage
	var freed int64
	for _, u := range usage {
		if match != nil && !match(u) {
			continue
		}
		var err error
		switch u.Kind {
		case "step":
			err = os.Remove(e.dir("records", u.ID+".json"))
		case "context":
			err = os.Remove(e.dir("contexts", u.ID+".json"))
		case "mount":
			if !all {
				continue
			}
			if err = os.RemoveAll(e.dir("mounts", u.ID)); err == nil {
				freed += u.Size
			}
		case "image":
			if inUse["sha256:"+u.ID] != nil {
				continue
			}
			im, lerr := e.Store.Lookup("sha256:" + u.ID)
			if lerr != nil {
				continue
			}
			for _, d := range im.Config.RootFS.DiffIDs {
				layers[d] = true
			}
			err = e.Store.Remove(im.ID)
		}
		if err == nil {
			removed = append(removed, u)
		}
	}
	ids := make([]string, 0, len(layers))
	for d := range layers {
		ids = append(ids, d)
	}
	freed += e.deleteLayers(ids)
	e.mu.Lock()
	e.hashes = map[blobKey]string{}
	e.mu.Unlock()
	return removed, freed, nil
}
