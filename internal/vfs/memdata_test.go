package vfs

import (
	"bytes"
	"io"
	"math/rand"
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
)

// A file can be far larger than memory, as long as little of it is written.
func TestMemDataSparse(t *testing.T) {
	const size = 2 << 40
	m := &MemData{}
	if err := m.Truncate(size); err != nil {
		t.Fatal(err)
	}
	m.WriteAt([]byte("end"), size-3)
	m.WriteAt([]byte("mid"), size/2-1) // over the border of two chunks
	b := make([]byte, 5)
	for _, c := range []struct {
		off  int64
		want string
	}{{0, "\x00\x00\x00\x00\x00"}, {size/2 - 2, "\x00mid\x00"}, {size - 4, "\x00end"}} {
		if n, err := m.ReadAt(b, c.off); err != nil || string(b[:n]) != c.want {
			t.Errorf("at %d: %q, %v", c.off, b[:n], err)
		}
	}
	if _, err := m.ReadAt(b, size); err != io.EOF {
		t.Error("at the end:", err)
	}
	if m.Size() != size || len(m.chunks) != 3 {
		t.Error(m.Size(), len(m.chunks))
	}
}

// Random operations have the same effect as on a plain buffer.
func TestMemDataRandom(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	m, want := &MemData{}, []byte{}
	for i := range 400 {
		off := r.Intn(5 * memChunk)
		if r.Intn(4) == 0 {
			m.Truncate(int64(off))
			want = append(want[:min(off, len(want)):min(off, len(want))], make([]byte, max(0, off-len(want)))...)
		} else {
			p := make([]byte, 1+r.Intn(2*memChunk))
			r.Read(p)
			m.WriteAt(p, int64(off))
			if end := off + len(p); end > len(want) {
				want = append(want, make([]byte, end-len(want))...)
			}
			copy(want[off:], p)
		}
		got := make([]byte, len(want)+10)
		n, _ := m.ReadAt(got, 0)
		if m.Size() != int64(len(want)) || !bytes.Equal(got[:n], want) {
			t.Fatalf("differs after step %d", i)
		}
	}
}

// Holes stay holes when the tree is saved, both as a root and in a snapshot.
func TestMemDataSave(t *testing.T) {
	const size = 2 << 40
	check := func(how string, d Data) {
		t.Helper()
		m, ok := d.(*MemData)
		if !ok || m.Size() != size || len(m.chunks) != 2 {
			t.Fatalf("%s: %T of %d bytes", how, d, d.Size())
		}
		b := make([]byte, 4)
		if m.ReadAt(b, 0); string(b) != "head" {
			t.Errorf("%s: %q at the start", how, b)
		}
		if m.ReadAt(b, size-4); string(b) != "tail" {
			t.Errorf("%s: %q at the end", how, b)
		}
	}
	m := newMemData([]byte("head"))
	m.WriteAt([]byte("tail"), size-4)

	upper := t.TempDir()
	root := NewDir(NewFS(upper), 0o755)
	n := NewInode(root.FS, S_IFREG|0o644)
	n.Data = m
	root.SetChild("f", n)
	var b bytes.Buffer
	if err := SaveRoot(&b, root, nil); err != nil {
		t.Fatal(err)
	}
	got, err := LoadRoot(&b, upper, nil)
	if err != nil {
		t.Fatal(err)
	}
	check("root", got.Entries()["f"].Data)

	var blobs []byte
	s := &Saver{Blob: func(b []byte) (int64, error) {
		blobs = append(blobs, b...)
		return int64(len(blobs) - len(b)), nil
	}}
	id, err := s.Data(m)
	if err != nil {
		t.Fatal(err)
	}
	l := &Loader{Img: s.Image(), Blob: func(off, n int64) ([]byte, error) { return blobs[off : off+n], nil }}
	d, err := l.Data(id)
	if err != nil {
		t.Fatal(err)
	}
	check("snapshot", d)
}
