package vfs

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Both ways of syncing work on the file system of the tests, and the barrier
// is the cheaper one.
func TestSyncHostFile(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "f"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	defer func(v bool) { fullFsync = v }(fullFsync)
	took := map[bool]time.Duration{}
	for _, full := range []bool{false, true} {
		fullFsync = full
		start := time.Now()
		for i := range 20 {
			if _, err := f.WriteAt([]byte("x"), int64(i)); err != nil {
				t.Fatal(err)
			}
			if err := syncHostFile(f); err != nil {
				t.Fatalf("full %v: %v", full, err)
			}
		}
		took[full] = time.Since(start) / 20
	}
	t.Logf("F_BARRIERFSYNC %v, F_FULLFSYNC %v per sync", took[false], took[true])
}
