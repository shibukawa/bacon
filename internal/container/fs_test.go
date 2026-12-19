package container

import "testing"

// TestFallocate runs testdata/fallocate on a file in memory, in the
// container's writable layer on disk and in a bind mount.
func TestFallocate(t *testing.T) {
	t.Run("memfs", func(t *testing.T) { runGuestGo(t, "fallocate") })
	t.Run("disk", func(t *testing.T) {
		runGuestGoWith(t, "fallocate", func(s *Spec) { s.MemFS = false })
	})
	t.Run("bind", func(t *testing.T) {
		dir := t.TempDir()
		runGuestGoWith(t, "fallocate", func(s *Spec) {
			s.Binds = []Bind{{Host: dir, Guest: "/mnt"}}
			s.Cmd = append(s.Cmd, "/mnt/falloc")
		})
	})
}
