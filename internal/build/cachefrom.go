package build

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"sync"

	controlapi "github.com/moby/buildkit/api/services/control"

	"github.com/shibukawa/bacon/internal/image"
)

// Images as a source of the build cache (--cache-from), like BuildKit's
// inline cache: an image built with --build-arg BUILDKIT_INLINE_CACHE=1 (or
// --cache-to type=inline) has the cache keys of the steps that made its
// layers in its config. Cache keys depend only on the steps and the contents
// they see (cacheKey), so they hold on other machines too. A build with
// --cache-from that image takes the layers of the steps it shares with it
// from the image, pulled first if it is not here.

// inlineCacheKey is the field of the image config with the cache keys.
// BuildKit's own (moby.buildkit.cache.v0) has another format.
const inlineCacheKey = "bacon.buildcache.v0"

// inlineEntry says that the step with the cache key made the first Layers
// layers of the image.
type inlineEntry struct {
	Key    string `json:"key"`
	Layers int    `json:"layers"`
}

// buildCache is the part of a job about cache keys.
type buildCache struct {
	mu     sync.Mutex
	steps  map[string]*ref // the single output of each step by cache key, of this build
	from   map[string]*ref // steps of the images of --cache-from
	inline bool            // put the cache keys into the image
}

// ranStep records the outputs of a step.
func (c *buildCache) ranStep(key string, outs []*ref) {
	if len(outs) != 1 || outs[0] == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.steps == nil {
		c.steps = map[string]*ref{}
	}
	c.steps[key] = outs[0]
}

// fromImages returns the outputs of a step from an image of --cache-from.
func (c *buildCache) fromImages(key string) []*ref {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.from[key]; r != nil {
		return []*ref{r}
	}
	return nil
}

// entries returns the cache keys of the steps whose outputs are a part of
// layers from the bottom.
func (c *buildCache) entries(layers []string) []inlineEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []inlineEntry
	for k, r := range c.steps {
		if n := len(r.layers); n > 0 && n <= len(layers) && slices.Equal(r.layers, layers[:n]) {
			out = append(out, inlineEntry{k, n})
		}
	}
	slices.SortFunc(out, func(a, b inlineEntry) int {
		if a.Layers != b.Layers {
			return a.Layers - b.Layers
		}
		if a.Key < b.Key {
			return -1
		}
		return 1
	})
	return out
}

// truthy is how BuildKit reads BUILDKIT_INLINE_CACHE.
func truthy(s string) bool {
	b, _ := strconv.ParseBool(s)
	return b
}

// importCache takes the cache keys of the images of --cache-from, pulling
// those that are not here. What cannot be used is reported as a warning
// of the build.
func (j *job) importCache(refs []string) {
	for _, name := range refs {
		if err := j.importImageCache(name); err != nil {
			j.warn(&controlapi.VertexWarning{Short: []byte(fmt.Sprintf("--cache-from %s is not used: %v", name, err))})
		}
	}
}

func (j *job) importImageCache(name string) error {
	e := j.e
	im, err := e.Store.Lookup(name)
	if err != nil || !e.haveLayers(im.Config.RootFS.DiffIDs) {
		t := j.newTask("", "importing cache from "+name, nil)
		t.start()
		im, err = e.Store.PullWith(j.ctx, name, image.PullOptions{Creds: j.credentials(), Hidden: true})
		t.finish(false, err)
		if err != nil {
			return fmt.Errorf("cannot pull it: %w", err)
		}
	}
	var cfg map[string]json.RawMessage
	if err := json.Unmarshal(im.RawConfig, &cfg); err != nil {
		return err
	}
	raw, ok := cfg[inlineCacheKey]
	if !ok {
		return fmt.Errorf("the image has no cache keys; build it with --build-arg BUILDKIT_INLINE_CACHE=1 or --cache-to type=inline")
	}
	var entries []inlineEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return fmt.Errorf("invalid cache keys: %w", err)
	}
	layers := im.Config.RootFS.DiffIDs
	c := &j.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.from == nil {
		c.from = map[string]*ref{}
	}
	for _, x := range entries {
		if x.Layers > 0 && x.Layers <= len(layers) {
			c.from[x.Key] = &ref{layers: slices.Clone(layers[:x.Layers])}
		}
	}
	return nil
}
