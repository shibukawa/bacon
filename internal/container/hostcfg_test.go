package container

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/whptest"
)

func alpine(t *testing.T) (*image.Store, *image.Image) {
	t.Helper()
	whptest.Need(t)
	store, err := image.Open(image.DefaultRoot())
	if err != nil {
		whptest.Skip(t, err)
	}
	im, err := store.Lookup("alpine")
	if err != nil {
		whptest.Skip(t, "needs the alpine image:", err)
	}
	return store, im
}

func start(t *testing.T, store *image.Store, spec Spec) *Container {
	t.Helper()
	c, err := Create(store, testID(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Remove)
	if err := c.Start(); err != nil {
		c.Close()
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

// TestTmpfsSizes checks the sizes of tmpfs mounts and /dev/shm: writes
// beyond them fail with ENOSPC, and df shows them.
func TestTmpfsSizes(t *testing.T) {
	store, im := alpine(t)
	tmp, err := ParseTmpfs("/tmp", "size=1m")
	if err != nil {
		t.Fatal(err)
	}
	var out syncBuf
	c := start(t, store, Spec{
		Image: im, RAM: 256 << 20, MemFS: true, Stdout: &out, Stderr: &out, Cmd: []string{"sleep", "60"},
		Tmpfs: []Tmpfs{tmp}, ShmSize: 2 << 20,
	})
	for _, tc := range []struct{ name, script, want string }{
		{"tmpfs size", `dd if=/dev/zero of=/tmp/big bs=1024 count=2048 2>&1 | grep -o 'No space left on device' | head -1`, "No space left on device"},
		{"tmpfs df", `rm -f /tmp/big; dd if=/dev/zero of=/tmp/a bs=1024 count=512 2>/dev/null; df -k /tmp | awk 'NR==2 {print $2, $3}'`, "1024 512"},
		{"shm full", `dd if=/dev/zero of=/dev/shm/big bs=1M count=3 2>&1 | grep -o 'No space left on device' | head -1; rm /dev/shm/big`, "No space left on device"},
		{"shm df", `df -k /dev/shm | awk 'NR==2 {print $2}'`, "2048"},
	} {
		if got := run(t, c, "sh", "-c", tc.script); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestDefaultShmSize checks that /dev/shm has 64 MiB without --shm-size, as
// in Docker: df, /proc/mounts and ENOSPC agree.
func TestDefaultShmSize(t *testing.T) {
	store, im := alpine(t)
	var out syncBuf
	c := start(t, store, Spec{Image: im, RAM: 256 << 20, MemFS: true, Stdout: &out, Stderr: &out, Cmd: []string{"sleep", "60"}})
	for _, tc := range []struct{ name, script, want string }{
		{"df", `df -k /dev/shm | awk 'NR==2 {print $2}'`, "65536"},
		{"full", `dd if=/dev/zero of=/dev/shm/big bs=1M count=65 2>&1 | grep -o 'No space left on device' | head -1; rm /dev/shm/big`, "No space left on device"},
		{"fits", `dd if=/dev/zero of=/dev/shm/big bs=1M count=63 2>/dev/null && echo ok; rm /dev/shm/big`, "ok"},
	} {
		if got := run(t, c, "sh", "-c", tc.script); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestCheckpointTmpfs checks that a restored copy keeps the sizes of tmpfs
// and /dev/shm, counting the files that were there.
func TestCheckpointTmpfs(t *testing.T) {
	store, im := alpine(t)
	tmp, err := ParseTmpfs("/tmp", "size=1m")
	if err != nil {
		t.Fatal(err)
	}
	var out1, out2 syncBuf
	spec := Spec{
		Image: im, RAM: 256 << 20, Stdout: &out1, Stderr: &out1, Cmd: []string{"sleep", "600"},
		Tmpfs: []Tmpfs{tmp}, ShmSize: 2 << 20,
	}
	c := start(t, store, spec)
	if got := run(t, c, "sh", "-c", `dd if=/dev/zero of=/tmp/a bs=1024 count=512 2>/dev/null && dd if=/dev/zero of=/dev/shm/a bs=1024 count=1536 2>/dev/null && echo ok`); got != "ok" {
		t.Fatalf("filling the tmpfs: %q", got)
	}
	nid := testID()
	ck, err := checkpointCopy(c, store, nid)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	spec.Stdout, spec.Stderr = &out2, &out2
	r, err := Restore(store, nid, spec, ckFile(store, nid, ck))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Remove()
	defer r.Close()
	for _, tc := range []struct{ name, script, want string }{
		{"tmpfs full", `dd if=/dev/zero of=/tmp/b bs=1024 count=1024 2>&1 | grep -o 'No space left on device' | head -1`, "No space left on device"},
		{"tmpfs df", `rm -f /tmp/b; df -k /tmp | awk 'NR==2 {print $2, $3}'`, "1024 512"},
		{"shm full", `dd if=/dev/zero of=/dev/shm/b bs=1024 count=1024 2>&1 | grep -o 'No space left on device' | head -1`, "No space left on device"},
		{"shm df", `rm -f /dev/shm/b; df -k /dev/shm | awk 'NR==2 {print $2, $3}'`, "2048 1536"},
	} {
		if got := run(t, r, "sh", "-c", tc.script); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestVolumeBelowBind checks that a new volume below a bind mount gets the
// files of the image, not those of the host directory above it.
func TestVolumeBelowBind(t *testing.T) {
	store, im := alpine(t)
	cover, below := t.TempDir(), t.TempDir()
	var out syncBuf
	c := start(t, store, Spec{
		Image: im, RAM: 256 << 20, MemFS: true, Stdout: &out, Stderr: &out, Cmd: []string{"sleep", "60"},
		Binds: []Bind{{Host: below, Guest: "/lib/apk/db", Populate: true}, {Host: cover, Guest: "/lib/apk"}},
	})
	if _, err := os.Stat(filepath.Join(below, "installed")); err != nil {
		t.Errorf("a volume below a bind mount: %v", err)
	}
	if got := run(t, c, "sh", "-c", "test -s /lib/apk/db/installed && echo ok"); got != "ok" {
		t.Errorf("in the container: %q", got)
	}
}
