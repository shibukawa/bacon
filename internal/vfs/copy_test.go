package vfs

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

func putNode(t *testing.T, dir *Inode, name string, mode uint32, data string) *Inode {
	t.Helper()
	n, err := dir.Create(name, mode, 1, 2)
	if err != nil {
		t.Fatal(name, err)
	}
	if mode&S_IFMT == S_IFREG {
		d, err := n.Writable()
		if err != nil {
			t.Fatal(err)
		}
		d.WriteAt([]byte(data), 0)
	} else if mode&S_IFMT == S_IFLNK {
		n.Target = data
	}
	return n
}

func content(n *Inode) string {
	b := make([]byte, n.Size())
	n.Data.ReadAt(b, 0)
	return string(b)
}

func tarOf(t *testing.T, n *Inode, name string) (*bytes.Buffer, []string) {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	if err := Export(tw, n, name); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	var names []string
	for tr := tar.NewReader(bytes.NewReader(b.Bytes())); ; {
		h, err := tr.Next()
		if err == io.EOF {
			return &b, names
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
}

func TestExportImport(t *testing.T) {
	host := t.TempDir()
	os.WriteFile(filepath.Join(host, "h"), []byte("host"), 0o644)
	src := NewDir(NewFS(""), 0o755)
	sub := putNode(t, src, "sub", S_IFDIR|0o2750, "")
	f := putNode(t, sub, "f.txt", S_IFREG|0o4711, "data")
	f.Mtime = time.Unix(1e9, 0)
	f.Nlink++
	sub.SetChild("hard", f)
	putNode(t, sub, "soft", S_IFLNK|0o777, "../x")
	m, err := NewHostDir(host)
	if err != nil {
		t.Fatal(err)
	}
	Mount(putNode(t, sub, "mnt", S_IFDIR|0o755, ""), m)

	if _, names := tarOf(t, f, "f.txt"); len(names) != 1 || names[0] != "f.txt" {
		t.Error(names)
	}
	// The names that docker cp CONTAINER:/sub/. relies on.
	if _, names := tarOf(t, sub, "."); names[0] != "./" || names[1] != "./f.txt" {
		t.Error(names)
	}
	b, names := tarOf(t, sub, "sub")
	if len(names) != 6 || names[0] != "sub/" || names[1] != "sub/f.txt" {
		t.Error(names)
	}

	root := NewDir(NewFS(t.TempDir()), 0o755)
	defer root.FS.CloseFiles()
	dst := putNode(t, root, "dst", S_IFDIR|0o755, "")
	var events int
	err = Import(Walker{Root: root}, dst, b, ImportOptions{Notify: func(*Inode, string, *Inode, HostEvent) { events++ }})
	if err != nil {
		t.Fatal(err)
	}
	got := dst.Child("sub")
	g := got.Child("f.txt")
	if got.Mode != S_IFDIR|0o2750 || g.Mode != S_IFREG|0o4711 || g.UID != 1 || g.GID != 2 || content(g) != "data" || !g.Mtime.Equal(f.Mtime) {
		t.Errorf("%o %o %d:%d %q %v", got.Mode, g.Mode, g.UID, g.GID, content(g), g.Mtime)
	}
	if got.Child("hard") != g || g.Nlink != 2 || got.Child("soft").Target != "../x" {
		t.Error("links are different")
	}
	if h := got.Child("mnt").Child("h"); h == nil || content(h) != "host" {
		t.Error("the mount is missing")
	}
	if events != 6 {
		t.Error("events:", events)
	}
}

func oneFile(name, data string) io.Reader {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o600, Uid: 5, Gid: 6, Size: int64(len(data))})
	io.WriteString(tw, data)
	tw.Close()
	return &b
}

func TestImportExisting(t *testing.T) {
	root := NewDir(NewFS(""), 0o755)
	dst := putNode(t, root, "dst", S_IFDIR|0o755, "")
	old := putNode(t, dst, "f", S_IFREG|0o644, "old")
	putNode(t, dst, "d", S_IFDIR|0o755, "")
	w := Walker{Root: root}
	if err := Import(w, dst, oneFile("f", "new"), ImportOptions{Owner: &[2]uint32{7, 8}}); err != nil {
		t.Fatal(err)
	}
	// Programs that have the old file open keep it.
	if f := dst.Child("f"); content(f) != "new" || content(old) != "old" || f.UID != 7 || f.GID != 8 {
		t.Errorf("%q %q %d:%d", content(f), content(old), f.UID, f.GID)
	}
	if err := Import(w, dst, oneFile("d", "x"), ImportOptions{KeepType: true}); !errors.Is(err, errKeepType) {
		t.Error("a directory was replaced:", err)
	}
	// The archive cannot leave the directory.
	if err := Import(w, dst, oneFile("../../out", "x"), ImportOptions{}); err != nil || dst.Child("out") == nil || root.Child("out") != nil {
		t.Error("escaped:", err)
	}
	dst.FS.ReadOnly = true
	if err := Import(w, dst, oneFile("f", "x"), ImportOptions{}); !errors.Is(err, EROFS) {
		t.Error(err)
	}
}

func TestShareHost(t *testing.T) {
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "d"), 0o755)
	os.WriteFile(filepath.Join(dir, "d", "f"), nil, 0o644)
	for _, share := range []bool{false, true} {
		n, err := NewHostDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		want := uint32(0o755)
		if share {
			n.ShareHost()
			want = 0o777
		}
		d := n.Child("d")
		if f := d.Child("f"); n.Mode != S_IFDIR|want || d.Mode != S_IFDIR|want || f.Mode != S_IFREG|want {
			t.Errorf("%v: %o %o %o", share, n.Mode, d.Mode, f.Mode)
		}
		// What a guest creates has the mode it asks for.
		c, err := d.Create("new", S_IFREG|0o600, 0, 0)
		if err != nil || c.Mode != S_IFREG|0o600 {
			t.Error(c, err)
		}
		d.Unlink("new")
	}
}
