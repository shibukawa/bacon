package pcache

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/shibukawa/bacon/internal/lockdown"
)

// TestConfined shares a page with a process that is confined as those of
// containers are.
func TestConfined(t *testing.T) {
	if root := os.Getenv("PCACHE_CONFINED"); root != "" {
		if !lockdown.Confined() {
			t.Fatal("not confined")
		}
		c, err := Open(root, 4<<20)
		if err != nil {
			t.Fatal(err)
		}
		idx, ok := c.Get(Key{Layer: 1, Off: 0, N: 10}, func([]byte) { t.Error("the page was not shared") })
		if !ok || c.Page(idx)[0] != 7 {
			t.Fatalf("page: %v", ok)
		}
		if _, ok := c.Get(Key{Layer: 2, Off: 0, N: 10}, fill(8)); !ok {
			t.Fatal("Get failed")
		}
		if !processAlive(uint32(os.Getppid()), 0) {
			t.Error("a process that may not be looked at counts as ended")
		}
		return
	}
	t.Setenv("BACON_LOCKDOWN", "")
	root := t.TempDir()
	c, err := Open(root, 4<<20)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Get(Key{Layer: 1, Off: 0, N: 10}, fill(7)); !ok {
		t.Fatal("Get failed")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestConfined$", "-test.v")
	cmd.Env = append(os.Environ(), "PCACHE_CONFINED="+root)
	done, err := lockdown.Prepare(cmd, lockdown.Process{Root: root, Write: []string{filepath.Join(root, "containers", "c")}})
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, ok := c.Get(Key{Layer: 2, Off: 0, N: 10}, func([]byte) { t.Error("the page of the confined process was not shared") }); !ok {
		t.Fatal("Get failed")
	}
}
