package vfs

import (
	"os"
	"testing"
)

func TestRemoveFiles(t *testing.T) {
	dir := t.TempDir()
	fs := NewFS(dir)
	var ds []WritableData
	for range 3 {
		d, err := fs.newData()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.WriteAt([]byte("x"), 0); err != nil {
			t.Fatal(err)
		}
		ds = append(ds, d)
	}
	fs.RemoveFiles()
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("%d files left", len(ents))
	}
	// A late write must not bring a file back.
	if _, err := ds[0].WriteAt([]byte("y"), 0); err == nil {
		t.Error("write to a removed file succeeded")
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("%d files after a late write", len(ents))
	}
}
