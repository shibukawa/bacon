package vfs

import (
	"os"
	"path/filepath"
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
)

// mountVolume mounts the host directory dir with the metadata in meta.
func mountVolume(t *testing.T, dir, meta string) *Inode {
	t.Helper()
	top, err := NewHostDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	m, err := LoadVolumeMeta(meta, dir)
	if err != nil {
		t.Fatal(err)
	}
	top.FS.Meta = m
	m.Apply(top)
	return top
}

func lookup(t *testing.T, top *Inode, p string) *Inode {
	t.Helper()
	n, err := Walker{Root: top}.Lookup(top, p, false)
	if err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	return n
}

// TestVolumeMeta keeps owners, modes and extended attributes of the files of
// a volume from one mount to the next, also of renamed ones.
func TestVolumeMeta(t *testing.T) {
	base := t.TempDir()
	dir, meta := filepath.Join(base, "_data"), filepath.Join(base, "meta.json")
	os.MkdirAll(filepath.Join(dir, "sub", "deep"), 0o755)
	os.WriteFile(filepath.Join(dir, "sub", "deep", "f"), nil, 0o644)

	top := mountVolume(t, dir, meta)
	top.UID, top.GID, top.Mode = 999, 999, S_IFDIR|0o700
	f, err := top.Create("pg", S_IFREG|0o600, 999, 1000)
	if err != nil {
		t.Fatal(err)
	}
	f.Xattr = map[string][]byte{"user.x": []byte("y")}
	deep := lookup(t, top, "/sub/deep/f")
	deep.UID = 5
	if _, err := top.Create("plain", S_IFREG|0o755, 0, 0); err != nil { // as host files are: not kept
		t.Fatal(err)
	}
	if err := top.FS.Meta.Save(top); err != nil {
		t.Fatal(err)
	}

	// The next mount; a directory is renamed before its files are looked at.
	top = mountVolume(t, dir, meta)
	if top.UID != 999 || top.GID != 999 || top.Mode != S_IFDIR|0o700 {
		t.Errorf("top: %d:%d %o", top.UID, top.GID, top.Mode)
	}
	f = lookup(t, top, "/pg")
	if f.UID != 999 || f.GID != 1000 || f.Mode != S_IFREG|0o600 || string(f.Xattr["user.x"]) != "y" {
		t.Errorf("pg: %d:%d %o %v", f.UID, f.GID, f.Mode, f.Xattr)
	}
	if err := Rename(top, "sub", top, "moved"); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(dir, "pg")) // by someone else
	if err := top.FS.Meta.Save(top); err != nil {
		t.Fatal(err)
	}

	top = mountVolume(t, dir, meta)
	if n := lookup(t, top, "/moved/deep/f"); n.UID != 5 {
		t.Errorf("renamed: uid %d", n.UID)
	}
	m, _ := readVolumeMeta(meta)
	if _, ok := m["pg"]; ok || len(m) != 2 {
		t.Errorf("kept: %v", m)
	}
}

// TestVolumeMetaShared: two containers use a volume at once; each keeps
// what it changed, not what it read before the other changed it.
func TestVolumeMetaShared(t *testing.T) {
	base := t.TempDir()
	dir, meta := filepath.Join(base, "_data"), filepath.Join(base, "meta.json")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "a"), nil, 0o644)
	os.WriteFile(filepath.Join(dir, "b"), nil, 0o644)
	one, two := mountVolume(t, dir, meta), mountVolume(t, dir, meta)
	lookup(t, one, "/a").UID = 1
	lookup(t, two, "/a") // loaded, unchanged
	lookup(t, two, "/b").UID = 2
	if err := one.FS.Meta.Save(one); err != nil {
		t.Fatal(err)
	}
	if err := two.FS.Meta.Save(two); err != nil {
		t.Fatal(err)
	}
	top := mountVolume(t, dir, meta)
	if a, b := lookup(t, top, "/a").UID, lookup(t, top, "/b").UID; a != 1 || b != 2 {
		t.Errorf("owners: a %d, b %d", a, b)
	}
}
