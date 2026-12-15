package vfs

import (
	"bytes"
	"path/filepath"
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
)

func TestSaveLoad(t *testing.T) {
	upper := t.TempDir()
	root := NewDir(NewFS(upper), 0o755)
	etc, _ := root.Create("etc", S_IFDIR|0o755, 0, 0)
	f, err := etc.Create("passwd", S_IFREG|0o644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	w, _ := f.Writable()
	w.WriteAt([]byte("root:x:0:0\n"), 0)
	etc.SetChild("passwd.link", f) // hard link
	link := NewInode(root.FS, S_IFLNK|0o777)
	link.Target = "/etc/passwd"
	root.SetChild("p", link)
	tmp := NewDir(NewFS(""), 0o1777)
	m, _ := tmp.Create("mem", S_IFREG|0o600, 0, 0)
	mw, _ := m.Writable()
	mw.WriteAt([]byte("in memory"), 0)
	mp, _ := root.Create("tmp", S_IFDIR|0o755, 0, 0)
	Mount(mp, tmp)
	kernelNode := NewDir(NewFS(""), 0o555)
	proc, _ := root.Create("proc", S_IFDIR|0o555, 0, 0)
	Mount(proc, kernelNode)

	newUpper := t.TempDir()
	var blobs bytes.Buffer
	s := &Saver{
		Upper: map[string]string{upper: newUpper},
		Blob: func(p []byte) (int64, error) {
			off := int64(blobs.Len())
			blobs.Write(p)
			return off, nil
		},
		Ext: func(n *Inode) (int, bool) {
			if n == kernelNode {
				return 1, false
			}
			return 0, false
		},
	}
	id, err := s.Inode(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Wait(); err != nil {
		t.Fatal(err)
	}
	newProc := NewDir(NewFS(""), 0o555)
	l := &Loader{
		Img:  s.Image(),
		Blob: func(off, n int64) ([]byte, error) { return append([]byte(nil), blobs.Bytes()[off:off+n]...), nil },
		Ext:  func(int) *Inode { return newProc },
	}
	r, err := l.Inode(id)
	if err != nil {
		t.Fatal(err)
	}
	w2 := Walker{Root: r}
	got, err := w2.Lookup(r, "/p", true)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, _ := got.Data.ReadAt(buf, 0)
	if string(buf[:n]) != "root:x:0:0\n" {
		t.Fatalf("passwd = %q", buf[:n])
	}
	if hl, _ := w2.Lookup(r, "/etc/passwd.link", false); hl != got {
		t.Fatal("hard link not kept")
	}
	if hd, ok := got.Data.(*HostData); !ok || filepath.Dir(hd.Path) != newUpper {
		t.Fatalf("writable layer file not copied: %#v", got.Data)
	}
	// The copy is independent of the source.
	gw, _ := got.Writable()
	gw.WriteAt([]byte("ROOT"), 0)
	n, _ = f.Data.ReadAt(buf, 0)
	if string(buf[:4]) != "root" {
		t.Fatal("write to the copy changed the source")
	}
	mm, err := w2.Lookup(r, "/tmp/mem", true)
	if err != nil {
		t.Fatal(err)
	}
	n, _ = mm.Data.ReadAt(buf, 0)
	if string(buf[:n]) != "in memory" {
		t.Fatalf("mem = %q", buf[:n])
	}
	if pr, _ := w2.Lookup(r, "/proc", true); pr != newProc {
		t.Fatal("kernel inode not substituted")
	}
	if got.Ino != f.Ino || got.Mode != f.Mode {
		t.Fatal("inode fields not kept")
	}
}
