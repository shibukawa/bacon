package container

import "testing"

// TestCreateTogether runs testdata/mkdirrace: threads that create one name
// together (O_EXCL, mkdir, link, RENAME_NOREPLACE), in each kind of
// directory, must see one of them win and keep the others' files.
// PostgreSQL's parallel index builds lost their temporary files in memory.
func TestCreateTogether(t *testing.T) {
	g := guestImage(t, "mkdirrace")
	for _, c := range []struct {
		name, dir string
		with      func(*Spec)
	}{
		{"writable layer", "/tmp", func(s *Spec) { s.MemFS = false }},
		{"memfs", "/tmp", func(s *Spec) { s.MemFS = true }},
		{"tmpfs", "/t", func(s *Spec) { s.Tmpfs = []Tmpfs{{Guest: "/t", Mode: 0o1777}} }},
		{"bind mount", "/b", func(s *Spec) { s.Binds = []Bind{{Host: t.TempDir(), Guest: "/b"}} }},
	} {
		t.Run(c.name, func(t *testing.T) {
			if out := guestOutput(t, g, []string{"/mkdirrace", c.dir}, c.with); out != "ok\n" {
				t.Errorf("output:\n%s", out)
			}
		})
	}
}
