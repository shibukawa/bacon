package vfs

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

func TestSaveRoot(t *testing.T) {
	blob := bytes.NewReader([]byte("....layer"))
	layers := []io.ReaderAt{bytes.NewReader(nil), blob}
	upper := t.TempDir()
	root := NewDir(NewFS(upper), 0o755)
	defer root.FS.CloseFiles()
	create := func(dir *Inode, name string, mode uint32, data string) *Inode {
		t.Helper()
		n, err := dir.Create(name, mode, 1, 2)
		if err != nil {
			t.Fatal(err)
		}
		if n.IsReg() {
			if _, err := n.Data.(WritableData).WriteAt([]byte(data), 0); err != nil {
				t.Fatal(err)
			}
		}
		return n
	}
	dir := create(root, "dir", S_IFDIR|0o2750, "")
	file := create(dir, "file", S_IFREG|0o4711, "upper")
	file.Xattr = map[string][]byte{"user.x": {0, 1}}
	file.Nlink = 2
	root.SetChild("hard", file)
	create(dir, "gone", S_IFREG|0o644, "gone")
	if err := dir.Unlink("gone"); err != nil {
		t.Fatal(err)
	}
	link := create(root, "link", S_IFLNK|0o777, "")
	link.Target = "dir/file"
	dev := create(root, "dev0", S_IFCHR|0o600, "")
	dev.Rdev = 0x103
	mem := create(root, "mem", S_IFREG|0o644, "")
	mem.Data = newMemData([]byte("memory"))
	lay := create(root, "layer", S_IFREG|0o644, "")
	lay.Data = &BlobData{R: blob, Off: 4, N: 5, Layer: 77}
	// Neither mounts nor bind mounts of a single file are part of the tree.
	mp := create(root, "mnt", S_IFDIR|0o755, "")
	other := NewDir(NewFS(""), 0o700)
	create(other, "x", S_IFREG|0o644, "x")
	Mount(mp, other)
	hostFile := filepath.Join(t.TempDir(), "h")
	if err := os.WriteFile(hostFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	bound, err := NewHostDir(filepath.Dir(hostFile))
	if err != nil {
		t.Fatal(err)
	}
	root.SetChild("bound", bound.Child("h"))
	old := time.Unix(-5, 7) // also a time that UnixNano could hold, and one it could not
	dir.Mtime, file.Mtime = old, time.Unix(1<<40, 1)

	var b bytes.Buffer
	if err := SaveRoot(&b, root, layers); err != nil {
		t.Fatal(err)
	}
	root.FS.CloseFiles()
	if ents, _ := os.ReadDir(upper); len(ents) < 3 {
		t.Fatal("the unused file is gone already:", ents)
	}
	saved := b.Bytes()
	got, err := LoadRoot(bytes.NewReader(saved), upper, layers)
	if err != nil {
		t.Fatal(err)
	}
	defer got.FS.CloseFiles()

	var compare func(p string, a, b *Inode)
	compare = func(p string, a, b *Inode) {
		if b == nil {
			t.Errorf("%s is missing", p)
			return
		}
		if !metaOf(a).equal(func() inodeMeta { m := metaOf(b); m.data = a.Data; return m }()) ||
			a.Ino != b.Ino || a.Nlink != b.Nlink || !a.Atime.Equal(b.Atime) || !a.Ctime.Equal(b.Ctime) {
			t.Errorf("%s: %+v, want %+v", p, metaOf(b), metaOf(a))
		}
		if a.IsReg() {
			x, y := make([]byte, 100), make([]byte, 100)
			nx, _ := a.Data.ReadAt(x, 0)
			ny, _ := b.Data.ReadAt(y, 0)
			if a.Data.Size() != b.Data.Size() || !bytes.Equal(x[:nx], y[:ny]) {
				t.Errorf("%s: contents %q, want %q", p, y[:ny], x[:nx])
			}
		}
		kids := b.Entries()
		for name, c := range a.Entries() {
			if c.Host != "" {
				if kids[name] != nil {
					t.Errorf("%s%s was saved", p, name)
				}
				continue
			}
			compare(p+name+"/", c, kids[name])
		}
	}
	compare("/", root, got)
	if got.Child("hard") != got.Child("dir").Child("file") {
		t.Error("the hard link is a copy")
	}
	if m := got.Child("mnt"); m.Mounted != nil || len(m.Entries()) != 0 {
		t.Error("the mount was saved")
	}
	if d, ok := got.Child("layer").Data.(*BlobData); !ok || d.Layer != 77 {
		t.Error("the page cache does not know the layer file")
	}
	if ents, _ := os.ReadDir(upper); len(ents) != 1 {
		t.Error("files in the writable layer:", ents)
	}

	// New files take neither the storage nor the number of others.
	n := create(got, "new", S_IFREG|0o644, "new")
	if n.Ino <= got.Child("mnt").Ino {
		t.Error("inode number", n.Ino)
	}
	buf := make([]byte, 5)
	got.Child("hard").Data.ReadAt(buf, 0)
	if string(buf) != "upper" {
		t.Errorf("another file has the contents %q", buf)
	}

	if _, err := LoadRoot(bytes.NewReader(saved[:len(saved)/2]), upper, layers); err == nil {
		t.Error("loaded half a tree")
	}
	if _, err := LoadRoot(bytes.NewReader(saved), upper, layers[:1]); err == nil {
		t.Error("loaded without a layer")
	}
}
