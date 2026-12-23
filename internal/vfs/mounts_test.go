package vfs

import "testing"

// TestOwnMounts mounts in a namespace of its own: over /data, under a mount
// of all, and unmounting one of all, which the others still see.
func TestOwnMounts(t *testing.T) {
	root := NewDir(NewFS(""), 0o755)
	data := NewDir(root.FS, 0o755)
	root.SetChild("data", data)
	data.SetChild("app", NewDir(root.FS, 0o755))
	mnt := NewDir(root.FS, 0o755)
	root.SetChild("mnt", mnt)
	shared := NewDir(NewFS(""), 0o755)
	shared.SetChild("x", NewDir(shared.FS, 0o755))
	Mount(mnt, shared)

	ms := NewMounts()
	own := NewDir(NewFS(""), 0o751)
	ms.Mount(data, own)
	all, mine := Walker{Root: root}, Walker{Root: root, Mounts: ms}
	if _, err := all.Lookup(root, "/data/app", true); err != nil {
		t.Errorf("all: /data/app: %v", err)
	}
	if _, err := mine.Lookup(root, "/data/app", true); err == nil {
		t.Errorf("own: /data/app is seen through its tmpfs")
	}
	if n, _ := mine.Lookup(root, "/data/..", true); n != root {
		t.Errorf("own: /data/.. is not /")
	}
	if _, err := mine.Lookup(root, "/mnt/x", true); err != nil {
		t.Errorf("own: a mount of all: %v", err)
	}

	fork := ms.Fork()
	if !ms.Unmount(shared, func(r *Inode) *Inode {
		if r == shared {
			return mnt
		}
		return nil
	}) {
		t.Fatal("unmount of a mount of all")
	}
	if _, err := mine.Lookup(root, "/mnt/x", true); err == nil {
		t.Errorf("own: /mnt/x after unmounting it")
	}
	if _, err := all.Lookup(root, "/mnt/x", true); err != nil {
		t.Errorf("all: /mnt/x after another namespace unmounted it: %v", err)
	}
	if _, err := (Walker{Root: root, Mounts: fork}).Lookup(root, "/mnt/x", true); err != nil {
		t.Errorf("a copy made before: /mnt/x: %v", err)
	}
	if !ms.Unmount(own, nil) {
		t.Fatal("unmount of its own")
	}
	if _, err := mine.Lookup(root, "/data/app", true); err != nil {
		t.Errorf("own: /data/app after unmounting its tmpfs: %v", err)
	}
}
