package androidimg

import (
	"archive/zip"
	"bytes"
	"io"
	"testing"
)

// TestDecompressAPEXes: a compressed APEX (Android 16's of Google's
// modules) becomes the APEX in it, with the file's owner and label; an APEX
// that is not compressed stays as it is.
func TestDecompressAPEXes(t *testing.T) {
	mk := func(name string, body []byte, method uint16) []byte {
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		w, _ := z.CreateHeader(&zip.FileHeader{Name: name, Method: method})
		w.Write(body)
		z.Close()
		return b.Bytes()
	}
	inner := mk("apex_payload.img", []byte("payload"), zip.Store)
	files := map[string][]byte{
		"system/apex/com.google.android.os.statsd.apex": mk("original_apex", inner, zip.Deflate),
		"system/apex/com.android.runtime.apex":          inner,
		"system/etc/other.apex":                         mk("original_apex", inner, zip.Deflate),
	}
	tr := newTree()
	for p, b := range files {
		b := b
		tr.m[p] = &entry{mode: 0o644, size: int64(len(b)), xattrs: map[string][]byte{"security.selinux": []byte("u:object_r:system_file:s0\x00")},
			open: func() (io.ReaderAt, error) { return bytes.NewReader(b), nil }}
	}
	if err := decompressAPEXes(tr, &Sources{}); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string][]byte{
		"system/apex/com.google.android.os.statsd.apex": inner,
		"system/apex/com.android.runtime.apex":          inner,
		"system/etc/other.apex":                         files["system/etc/other.apex"],
	} {
		e := tr.get(p)
		if e == nil {
			t.Fatalf("%s: gone", p)
		}
		r, err := e.open()
		if err != nil {
			t.Fatal(err)
		}
		got := make([]byte, e.size)
		r.ReadAt(got, 0)
		if !bytes.Equal(got, want) || string(e.xattrs["security.selinux"]) != "u:object_r:system_file:s0\x00" {
			t.Errorf("%s: %d bytes, %q", p, len(got), e.xattrs)
		}
	}
}
