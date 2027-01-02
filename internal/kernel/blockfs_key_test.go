package kernel

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"testing"

	"github.com/shibukawa/bacon/internal/androidfs"
	"github.com/shibukawa/bacon/internal/vfs"
)

// The files of an image in a layer have keys for the shared page cache:
// the same for the same bytes, others for other files or images, none for
// an image that may change; and what the key loads is the file's.
func TestBlockDataPageKey(t *testing.T) {
	for _, name := range []string{"erofs-plain", "erofs", "ext4"} {
		f, err := os.Open("../androidfs/testdata/" + name + ".img.gz")
		if err != nil {
			t.Fatal(err)
		}
		zr, err := gzip.NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
		img, err := io.ReadAll(zr)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		afs, err := androidfs.Open(bytes.NewReader(img))
		if err != nil {
			t.Fatal(err)
		}
		image := dataID(&vfs.BlobData{Layer: 7, Off: 512})
		root, err := blockTree(afs, mixID(image, 0))
		if err != nil {
			t.Fatal(err)
		}
		file := func(p ...string) *blockData {
			n := root
			for _, c := range p {
				n = n.Child(c)
				if n == nil {
					t.Fatalf("%s: no %v", name, p)
				}
			}
			return n.Data.(*blockData)
		}
		big, hello := file("etc", "big.txt"), file("etc", "hello.txt")
		k1, load, ok := big.PageKey(4096, 4096)
		if !ok {
			t.Fatalf("%s: no key", name)
		}
		if k2, _, _ := big.PageKey(4096, 4096); k2 != k1 {
			t.Errorf("%s: keys differ for the same page", name)
		}
		if k3, _, _ := hello.PageKey(0, 4096); k3.Layer == k1.Layer {
			t.Errorf("%s: two files have one key", name)
		}
		other, _ := blockTree(afs, mixID(image, 4096))
		if k4, _, _ := other.Child("etc").Child("big.txt").Data.(*blockData).PageKey(4096, 4096); k4 == k1 {
			t.Errorf("%s: two images have one key", name)
		}
		got := make([]byte, k1.N)
		load(got)
		want := make([]byte, k1.N)
		big.ReadAt(want, 4096)
		if !bytes.Equal(got, want) {
			t.Errorf("%s: the key loads other bytes", name)
		}
		none, _ := blockTree(afs, 0)
		if _, _, ok := none.Child("etc").Child("big.txt").Data.(*blockData).PageKey(0, 4096); ok {
			t.Errorf("%s: a key for an image without an ID", name)
		}
	}
}
