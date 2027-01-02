package androidfs

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"testing"
)

// The fixtures in testdata were made in a container from the same files:
// mke2fs -d (ext4.img), mkfs.erofs -zlz4hc with compacted (erofs.img) and
// full (erofs-full.img, -Elegacy-compress) indexes, and uncompressed
// (erofs-plain.img). list.txt is what that container saw of the files.
func openFixture(t *testing.T, name string) FS {
	t.Helper()
	gz, err := os.Open("testdata/" + name + ".img.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	zr, err := gzip.NewReader(gz)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	f, err := Open(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestFixtures(t *testing.T) {
	want := map[string]string{
		"":                "dir 755 0:0",
		"bin":             "dir 755 0:0",
		"bin/hello":       "link ../etc/hello.txt",
		"bin/longlink":    "link /a/target/that/is/long/enough/to/need/a/block/of/its/own/xxxxxxxxxxxxxxxxxxxxxxxx",
		"bin/random.bin":  "file 4755 0:0 6b16e6ad95754519",
		"empty":           "dir 755 0:0",
		"etc":             "dir 755 0:0",
		"etc/big.txt":     "file 644 0:0 b542c2f292a70834",
		"etc/deep":        "dir 755 0:0",
		"etc/deep/er":     "dir 755 0:0",
		"etc/deep/er/one": "file 644 0:0 2d711642b726b044",
		"etc/hello.txt":   "file 640 1000:2000 29d71969c18dfc61",
	}
	for _, name := range []string{"ext4", "erofs", "erofs-full", "erofs-plain"} {
		t.Run(name, func(t *testing.T) {
			f := openFixture(t, name)
			got := map[string]string{}
			err := Walk(f, func(p string, n *Node) error {
				if p == "lost+found" {
					return nil
				}
				perm := n.Mode & fs.ModePerm
				if n.Mode&fs.ModeSetuid != 0 {
					perm |= 0o4000
				}
				switch {
				case n.Mode.IsDir():
					got[p] = fmt.Sprintf("dir %o %d:%d", perm, n.UID, n.GID)
				case n.Mode&fs.ModeSymlink != 0:
					got[p] = "link " + n.Link
				default:
					r, err := f.Open(n)
					if err != nil {
						return err
					}
					s := sha256.New()
					io.Copy(s, io.NewSectionReader(r, 0, n.Size))
					got[p] = fmt.Sprintf("file %o %d:%d %x", perm, n.UID, n.GID, s.Sum(nil)[:8])
				}
				if n.Mode&fs.ModeSymlink == 0 {
					if l := strings.TrimRight(string(n.Xattrs["security.selinux"]), "\x00"); l != "u:object_r:test_file:s0" {
						t.Errorf("%s: label %q", p, l)
					}
				}
				if e, ok := n.impl.(*erofsInode); ok && p == "etc/big.txt" {
					compressed := e.layout == erofsCompressedFull || e.layout == erofsCompressedComp
					if compressed != (name != "erofs-plain") {
						t.Errorf("big.txt: layout %d", e.layout)
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			for p, w := range want {
				if got[p] != w {
					t.Errorf("%s: got %q, want %q", p, got[p], w)
				}
			}
			for p := range got {
				if _, ok := want[p]; !ok {
					t.Errorf("%s: not expected (%s)", p, got[p])
				}
			}
		})
	}
}

func TestLZ4(t *testing.T) {
	// "abcabcabcabc..." : literals "abc", then a match of offset 3.
	src := []byte{0x3f, 'a', 'b', 'c', 3, 0, 5, 0x10, 'z'}
	dst := make([]byte, 3+24+1)
	n, err := lz4Decode(dst, src)
	if err != nil || n != len(dst) || string(dst) != "abc"+strings.Repeat("abc", 8)+"z" {
		t.Fatalf("%d %v %q", n, err, dst)
	}
	// Stopping where the output ends, as EROFS asks.
	short := make([]byte, 10)
	if n, err := lz4Decode(short, src); err != nil || n != 10 || string(short) != "abcabcabca" {
		t.Fatalf("%d %v %q", n, err, short)
	}
	if _, err := lz4Decode(make([]byte, 30), []byte{0x3f, 'a', 'b', 'c', 9, 0}); err == nil {
		t.Fatal("an offset beyond the output was taken")
	}
}

func TestSparse(t *testing.T) {
	// Header, then a raw chunk of a block, a fill of two, a hole of one.
	le := func(b []byte, v ...uint32) []byte {
		for _, x := range v {
			b = append(b, byte(x), byte(x>>8), byte(x>>16), byte(x>>24))
		}
		return b
	}
	var img []byte
	img = le(img, sparseMagic)
	img = append(img, 1, 0, 0, 0, 28, 0, 12, 0)
	img = le(img, 8, 4, 3, 0) // block size, blocks, chunks, checksum
	img = append(img, 0xC1, 0xCA, 0, 0)
	img = le(img, 1, 12+8)
	img = append(img, "rawbytes"...)
	img = append(img, 0xC2, 0xCA, 0, 0)
	img = le(img, 2, 12+4, 0x64636261) // "abcd"
	img = append(img, 0xC3, 0xCA, 0, 0)
	img = le(img, 1, 12)
	s, err := OpenSparse(bytes.NewReader(img))
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, s.Size())
	if _, err := s.ReadAt(b, 0); err != nil {
		t.Fatal(err)
	}
	if want := "rawbytes" + "abcdabcdabcdabcd" + "\x00\x00\x00\x00\x00\x00\x00\x00"; string(b) != want {
		t.Fatalf("%q", b)
	}
	part := make([]byte, 6)
	if _, err := s.ReadAt(part, 6); err != nil || string(part) != "esabcd" {
		t.Fatalf("%q %v", part, err)
	}
}

// Reads of parts of compressed files, as the guest reads pages, give what
// the compressed and the plain images have there.
func TestEROFSPartialReads(t *testing.T) {
	plain := openFixture(t, "erofs-plain")
	for _, name := range []string{"erofs", "erofs-full"} {
		f := openFixture(t, name)
		err := Walk(f, func(p string, n *Node) error {
			if !n.Mode.IsRegular() || n.Size == 0 {
				return nil
			}
			pn, err := lookup(plain, p)
			if err != nil {
				return err
			}
			want := make([]byte, n.Size)
			pr, _ := plain.Open(pn)
			if _, err := pr.ReadAt(want, 0); err != nil && err != io.EOF {
				return err
			}
			r, err := f.Open(n)
			if err != nil {
				return err
			}
			for _, c := range [][2]int64{{0, 1}, {1, 4096}, {4095, 2}, {n.Size / 3, 10000}, {n.Size - 1, 1}, {n.Size - 5000, 8192}} {
				off, l := max(c[0], 0), c[1]
				if off >= n.Size {
					continue
				}
				got := make([]byte, l)
				k, err := r.ReadAt(got, off)
				if err != nil && err != io.EOF {
					return fmt.Errorf("%s at %d: %w", p, off, err)
				}
				end := min(off+l, n.Size)
				if int64(k) != end-off || !bytes.Equal(got[:k], want[off:end]) {
					t.Errorf("%s %s: %d bytes at %d differ (got %d)", name, p, l, off, k)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// lookup finds the node at path p of f.
func lookup(f FS, p string) (*Node, error) {
	var found *Node
	err := Walk(f, func(q string, n *Node) error {
		if q == p {
			found = n
		}
		return nil
	})
	if err == nil && found == nil {
		err = fmt.Errorf("%s: not found", p)
	}
	return found, err
}
