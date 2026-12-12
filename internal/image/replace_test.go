package image

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestWriteFileConcurrent(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	if err := WriteFile(p, bytes.Repeat([]byte{'0'}, 1000)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 50 {
				if err := WriteFile(p, bytes.Repeat([]byte{byte('0' + i)}, 1000)); err != nil {
					t.Error(err)
					return
				}
				if b, err := os.ReadFile(p); err == nil && (len(b) != 1000 || b[0] != b[999]) {
					t.Errorf("torn read: %d bytes", len(b))
				}
			}
		})
	}
	wg.Wait()
	if ents, _ := os.ReadDir(filepath.Dir(p)); len(ents) != 1 {
		t.Errorf("leftover files: %v", ents)
	}
}
