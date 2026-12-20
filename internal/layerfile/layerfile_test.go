package layerfile

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// sample returns n bytes, part of which compresses and part of which does
// not.
func sample(n int) []byte {
	r := rand.New(rand.NewSource(1))
	b := make([]byte, n)
	for i := 0; i < n; {
		run := 1 + r.Intn(3*BlockSize)
		end := min(n, i+run)
		if r.Intn(2) == 0 {
			r.Read(b[i:end])
		} else {
			for j := i; j < end; j++ {
				b[j] = byte(j / 7)
			}
		}
		i = end
	}
	return b
}

func write(t testing.TB, data []byte, chunk int) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "layer.tar")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := NewWriter(f)
	for rest := data; len(rest) > 0; {
		n := min(chunk, len(rest))
		if _, err := w.Write(rest[:n]); err != nil {
			t.Fatal(err)
		}
		rest = rest[n:]
	}
	if w.Size() != int64(len(data)) {
		t.Fatalf("Size = %d, want %d", w.Size(), len(data))
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRoundTrip(t *testing.T) {
	for _, n := range []int{0, 1, 511, BlockSize - 1, BlockSize, BlockSize + 1, 5*BlockSize + 123, 40 * BlockSize} {
		data := sample(n)
		for _, chunk := range []int{1 << 20, 4096, 3*BlockSize + 1} {
			p := write(t, data, chunk)
			l, err := Open(p)
			if err != nil {
				t.Fatalf("n=%d: %v", n, err)
			}
			if l.Size() != int64(n) {
				t.Fatalf("n=%d: Size=%d", n, l.Size())
			}
			if sz, err := Size(p); err != nil || sz != int64(n) {
				t.Fatalf("n=%d: Size = %d, %v", n, sz, err)
			}
			got, err := io.ReadAll(l)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("n=%d chunk=%d: reading it all: %v, same=%v", n, chunk, err, bytes.Equal(got, data))
			}
			// Ranges, from many goroutines.
			var wg sync.WaitGroup
			for g := 0; g < 4 && n > 0; g++ {
				wg.Add(1)
				go func(seed int64) {
					defer wg.Done()
					r := rand.New(rand.NewSource(seed))
					buf := make([]byte, 3*BlockSize)
					for i := 0; i < 200; i++ {
						off := r.Intn(n)
						b := buf[:1+r.Intn(len(buf))]
						m, err := l.ReadAt(b, int64(off))
						want := data[off:min(n, off+len(b))]
						if m != len(want) || !bytes.Equal(b[:m], want) || (err != nil) != (m < len(b)) {
							t.Errorf("n=%d: ReadAt(%d, %d) = %d, %v", n, len(b), off, m, err)
							return
						}
					}
				}(int64(g))
			}
			wg.Wait()
			if _, err := l.Seek(-1, io.SeekEnd); n > 0 && err == nil {
				var b [2]byte
				if m, _ := l.Read(b[:]); m != 1 || b[0] != data[n-1] {
					t.Errorf("n=%d: the last byte after Seek: %d bytes", n, m)
				}
			}
			l.Close()
		}
	}
}

func TestSmaller(t *testing.T) {
	data := bytes.Repeat([]byte("the files of a layer are mostly like this\n"), 100000)
	p := write(t, data, 1<<20)
	fi, _ := os.Stat(p)
	if fi.Size() > int64(len(data))/4 {
		t.Errorf("%d bytes became %d", len(data), fi.Size())
	}
	// What does not shrink is not much larger.
	rnd := make([]byte, 10*BlockSize)
	rand.New(rand.NewSource(2)).Read(rnd)
	fi, _ = os.Stat(write(t, rnd, 1<<20))
	if over := fi.Size() - int64(len(rnd)); over > headerSize+footerSize+4*10 {
		t.Errorf("random data grew by %d bytes", over)
	}
}

// What is not one of these files, such as the tar itself, is not opened.
func TestNotLayerFile(t *testing.T) {
	data, _ := tarOf(t, 10, "dir")
	p := filepath.Join(t.TempDir(), "layer.tar")
	os.WriteFile(p, data, 0o644)
	if l, err := Open(p); err == nil {
		l.Close()
		t.Error("a tar was opened as a layer file")
	}
	if _, err := Size(p); err == nil {
		t.Error("a tar has a size as a layer file")
	}
}

// Whoever wrote a file is not trusted: a damaged one gives errors or other
// bytes (which the digest shows), and never reads or allocates past what
// the file holds.
func TestDamaged(t *testing.T) {
	data := sample(6*BlockSize + 77)
	good, err := os.ReadFile(write(t, data, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(data)
	check := func(name string, b []byte) {
		p := filepath.Join(t.TempDir(), "layer.tar")
		os.WriteFile(p, b, 0o644)
		l, err := Open(p)
		if err != nil {
			return
		}
		defer l.Close()
		h := sha256.New()
		if _, err := io.Copy(h, l); err == nil && [32]byte(h.Sum(nil)) == want && !bytes.Equal(b, good) {
			// Possible only where the change does not matter.
			t.Logf("%s: still the same contents", name)
		}
	}
	// A footer that claims more than the file has.
	for i, what := range []string{"headers at", "an index at", "a size of"} {
		b := bytes.Clone(good)
		binary.LittleEndian.PutUint64(b[len(b)-footerSize+8*i:], 1<<60)
		check(what, b)
		if _, err := open2(t, b); err == nil {
			t.Errorf("%s 1<<60 was accepted", what)
		}
	}
	for _, cut := range []int{1, footerSize, footerSize + 3, len(good) / 2, len(good) - headerSize} {
		if _, err := open2(t, good[:len(good)-cut]); err == nil {
			t.Errorf("a file %d bytes short was accepted", cut)
		}
	}
	r := rand.New(rand.NewSource(3))
	for i := 0; i < 300; i++ {
		b := bytes.Clone(good)
		for j := 0; j <= r.Intn(4); j++ {
			b[r.Intn(len(b))] ^= byte(1 + r.Intn(255))
		}
		check("flipped bytes", b)
	}
}

func open2(t *testing.T, b []byte) (*File, error) {
	p := filepath.Join(t.TempDir(), "layer.tar")
	os.WriteFile(p, b, 0o644)
	l, err := Open(p)
	if err == nil {
		l.Close()
	}
	return l, err
}

// tarOf returns a tar of n files, with names long enough for entries of
// their own, and what listing it gives.
func tarOf(t testing.TB, n int, dir string) ([]byte, []string) {
	var b bytes.Buffer
	var names []string
	tw := tar.NewWriter(&b)
	r := rand.New(rand.NewSource(4))
	for i := 0; i < n; i++ {
		name := dir + "/file" + string(rune('a'+i%26))
		if i%7 == 0 {
			name = "long/" + string(bytes.Repeat([]byte{'n'}, 150)) + "/" + name
		}
		h := &tar.Header{Name: name, Mode: 0o644, Typeflag: tar.TypeReg}
		var body []byte
		switch i % 4 {
		case 0:
			h.Typeflag, h.Linkname = tar.TypeSymlink, "target"
		case 1:
			h.Typeflag, h.Mode = tar.TypeDir, 0o755
		default:
			body = bytes.Repeat([]byte{byte(i)}, r.Intn(3*BlockSize))
		}
		h.Size = int64(len(body))
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		tw.Write(body)
		names = append(names, name)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes(), names
}

func list(t testing.TB, l *File) []string {
	t.Helper()
	if _, err := l.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	var names []string
	tr := tar.NewReader(l)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return names
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
}

func (l *File) blocksRead() (n int) {
	for i := range l.cache {
		if l.cache[i].buf != nil {
			n++
		}
	}
	return n
}

// Listing a layer reads its headers where they are together, and no blocks.
func TestList(t *testing.T) {
	data, names := tarOf(t, 400, "dir")
	p := write(t, data, 1<<20)
	l, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for round := 0; round < 2; round++ { // the second starts over
		if got := list(t, l); len(got) != len(names) || got[7] != names[7] || got[399] != names[399] {
			t.Fatalf("listed %d entries, want %d", len(got), len(names))
		}
	}
	if n := l.blocksRead(); n != 0 {
		t.Errorf("listing uncompressed blocks (%d kept)", n)
	}
	// Reading it all in pieces takes the same bytes from both places.
	l.Seek(0, io.SeekStart)
	var got bytes.Buffer
	if _, err := io.CopyBuffer(&got, struct{ io.Reader }{l}, make([]byte, 700)); err != nil || !bytes.Equal(got.Bytes(), data) {
		t.Fatalf("reading it all: %v, same=%v", err, bytes.Equal(got.Bytes(), data))
	}
	if err := l.Check(io.Discard); err != nil {
		t.Errorf("Check: %v", err)
	}
	fi, _ := os.Stat(p)
	t.Logf("%d bytes of tar, %d of headers, in %d", len(data), l.meta-l.meta0, fi.Size())
}

// What is not a tar is stored all the same.
func TestNotTar(t *testing.T) {
	data := sample(5 * BlockSize)
	l, err := Open(write(t, data, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	got, err := io.ReadAll(l)
	if err != nil || !bytes.Equal(got, data) || l.Check(io.Discard) != nil {
		t.Fatalf("reading it: %v", err)
	}
}

// Headers that say something else than the blocks: the digest of the layer
// covers the blocks, and Check refuses the file.
func TestHeadersDiffer(t *testing.T) {
	data, _ := tarOf(t, 50, "dir")
	other, _ := tarOf(t, 50, "bad")
	a, _ := os.ReadFile(write(t, data, 1<<20))
	b, _ := os.ReadFile(write(t, other, 1<<20))
	la, _ := Open(write(t, data, 1<<20))
	lb, _ := Open(write(t, other, 1<<20))
	defer la.Close()
	defer lb.Close()
	// The blocks of one with the headers of the other.
	var mixed []byte
	mixed = append(mixed, a[:la.meta0]...)
	mixed = append(mixed, b[lb.meta0:lb.meta]...)
	metaLen := lb.meta - lb.meta0
	mixed = append(mixed, a[la.meta:]...)
	binary.LittleEndian.PutUint64(mixed[len(mixed)-footerSize+8:], uint64(la.meta0+metaLen))
	p := filepath.Join(t.TempDir(), "layer.tar")
	os.WriteFile(p, mixed, 0o644)
	l, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if got := list(t, l); got[1] != "bad/fileb" {
		t.Fatalf("the file is not what this test means: %q", got[1])
	}
	h := sha256.New()
	err = l.Check(h)
	if [32]byte(h.Sum(nil)) != sha256.Sum256(data) {
		t.Error("the digest does not cover the blocks alone")
	}
	if err == nil {
		t.Error("Check accepted headers that differ from the blocks")
	}
}

// each runs a test for other levels and block sizes than files are written
// with, which are read all the same.
func each(t *testing.T, f func(t *testing.T)) {
	defer func(c codec) { writeCodec = c }(writeCodec)
	for name, c := range map[string]codec{
		"level 2":         {level: 2, shift: blockShift},
		"level 3, 256 KB": {level: 3, shift: 18},
		"level 12":        {level: 12, shift: blockShift},
	} {
		writeCodec = c
		t.Run(name, f)
	}
}

func TestMethods(t *testing.T) {
	each(t, func(t *testing.T) {
		TestRoundTrip(t)
		TestSmaller(t)
		TestList(t)
		TestNotTar(t)
		TestHeadersDiffer(t)
		TestDamaged(t)
	})
}

// Uncompressing a block into the middle of a buffer leaves the rest of it.
func TestDecodeInPlace(t *testing.T) {
	each(t, func(t *testing.T) {
		data := bytes.Repeat([]byte("0123456789abcdef"), 3<<writeCodec.shift/16)
		l, err := Open(write(t, data, 1<<20))
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		bs := 1 << l.shift
		buf := bytes.Repeat([]byte{0xee}, bs+2000)
		if _, err := l.ReadAt(buf[1000:1000+bs], 0); err != nil || !bytes.Equal(buf[1000:1000+bs], data[:bs]) {
			t.Fatalf("ReadAt: %v", err)
		}
		for i, c := range append(buf[:1000:1000], buf[1000+bs:]...) {
			if c != 0xee {
				t.Fatalf("byte %d around the block was written", i)
			}
		}
	})
}
