package main

import (
	"testing"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/pcache"
)

func TestOptions(t *testing.T) {
	root := t.TempDir()
	t.Setenv("BACON_PAGECACHE_MB", "")
	store, err := image.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	d, err := api.NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	t.Cleanup(func() { pcache.SetDefaultSize(pcache.DefaultMB) })
	applySettings(d, root, "")
	opts := map[string]interface {
		Set(string) error
	}{}
	for _, o := range serveOptions(d, root, "") {
		opts[o.Status().Name] = o
	}
	for _, c := range []struct {
		name, value string
		ok          bool
	}{
		{"publish-all", "yes", false}, {"publish-all", "1", true},
		{"traces", "ftp://x", false}, {"traces", "127.0.0.1:4318", false}, {"traces", "http://127.0.0.1:4318", true},
		{"page-cache", "-1", false}, {"page-cache", "1", false}, {"page-cache", "big", false}, {"page-cache", "512", true},
	} {
		if err := opts[c.name].Set(c.value); (err == nil) != c.ok {
			t.Errorf("%s=%q: %v", c.name, c.value, err)
		}
	}
	if !d.PublishAll() || d.ForwardTo() != "http://127.0.0.1:4318" {
		t.Errorf("not applied: %v %q", d.PublishAll(), d.ForwardTo())
	}
	s := loadSettings(root)
	if !s.PublishAll || s.Traces != "http://127.0.0.1:4318" || s.PageCacheMB == nil || *s.PageCacheMB != 512 {
		t.Errorf("kept: %+v", s)
	}

	// The next bacon serve takes them; its -otlp comes first.
	d2 := &api.Daemon{}
	applySettings(d2, root, "http://elsewhere:4318")
	if !d2.PublishAll() || d2.ForwardTo() != "http://elsewhere:4318" {
		t.Errorf("next serve: %v %q", d2.PublishAll(), d2.ForwardTo())
	}
	for _, o := range serveOptions(d2, root, "http://elsewhere:4318") {
		if st := o.Status(); st.Name == "traces" && st.Fixed == "" {
			t.Error("the value of -otlp can be changed on the page")
		}
		if st := o.Status(); st.Name == "page-cache" && st.Value != "512" {
			t.Errorf("page cache shown as %s", st.Value)
		}
	}
	t.Setenv("BACON_PAGECACHE_MB", "100")
	for _, o := range serveOptions(d2, root, "") {
		if st := o.Status(); st.Name == "page-cache" && st.Fixed == "" {
			t.Error("the size from BACON_PAGECACHE_MB can be changed on the page")
		}
	}
}
