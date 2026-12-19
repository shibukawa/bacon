package container

import (
	"os"
	"path/filepath"
	"testing"
)

// TestVolumeOwners checks that a volume keeps the owners and modes that a
// container gave its files for the next container (Bind.Meta), as a
// database directory must be 0700 and owned by the database user.
func TestVolumeOwners(t *testing.T) {
	store, im := alpine(t)
	base := t.TempDir()
	data := filepath.Join(base, "_data")
	os.Mkdir(data, 0o755)
	b := Bind{Host: data, Guest: "/data", OwnerOnly: true, Meta: filepath.Join(base, "meta.json")}
	var out syncBuf
	spec := Spec{Image: im, RAM: 256 << 20, MemFS: true, Stdout: &out, Stderr: &out, Cmd: []string{"sleep", "60"}, Binds: []Bind{b}}
	c := start(t, store, spec)
	if got := run(t, c, "sh", "-c", `mkdir -p /data/db/sub && echo x > /data/db/sub/f && chown -R 70:71 /data/db && chmod 700 /data/db && chmod 600 /data/db/sub/f && mv /data/db/sub /data/db/moved && echo ok`); got != "ok" {
		t.Fatalf("changing the volume: %q", got)
	}
	c.Close()

	c = start(t, store, spec)
	if got := run(t, c, "stat", "-c", "%u:%g %a", "/data/db", "/data/db/moved", "/data/db/moved/f"); got != "70:71 700\n70:71 755\n70:71 600" {
		t.Errorf("the next container sees %q", got)
	}
}
