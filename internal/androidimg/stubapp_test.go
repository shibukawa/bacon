package androidimg

import (
	"bytes"
	"compress/gzip"
	"io"
	"testing"
)

// TestDecompressStubApps: a compressed system app (X-Stub/X-Stub.apk and
// X/X.apk.gz) becomes X/X.apk, with the owner and label of the .gz, and its
// stub goes; a .gz without a stub stays as it is.
func TestDecompressStubApps(t *testing.T) {
	apk := bytes.Repeat([]byte("PK apk "), 1000)
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	w.Write(apk)
	w.Close()
	label := map[string][]byte{"security.selinux": []byte("u:object_r:system_file:s0\x00")}
	file := func(b []byte) *entry {
		return &entry{mode: 0o644, size: int64(len(b)), xattrs: label, open: func() (io.ReaderAt, error) { return bytes.NewReader(b), nil }}
	}
	tr := newTree()
	for _, d := range []string{"product/app", "product/app/Chrome", "product/app/Chrome-Stub", "system/etc"} {
		tr.mkdir(d)
	}
	tr.m["product/app/Chrome/Chrome.apk.gz"] = file(gz.Bytes())
	tr.m["product/app/Chrome-Stub/Chrome-Stub.apk"] = file([]byte("stub"))
	tr.m["system/etc/NOTICE.xml.gz"] = file(gz.Bytes())
	if err := decompressStubApps(tr, &Sources{}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"product/app/Chrome-Stub", "product/app/Chrome-Stub/Chrome-Stub.apk", "product/app/Chrome/Chrome.apk.gz"} {
		if tr.get(p) != nil {
			t.Errorf("%s: still there", p)
		}
	}
	if tr.get("system/etc/NOTICE.xml.gz") == nil {
		t.Error("NOTICE.xml.gz: gone")
	}
	e := tr.get("product/app/Chrome/Chrome.apk")
	if e == nil {
		t.Fatal("Chrome.apk: not there")
	}
	r, err := e.open()
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(io.NewSectionReader(r, 0, e.size))
	if !bytes.Equal(got, apk) || string(e.xattrs["security.selinux"]) != string(label["security.selinux"]) || e.mode != 0o644 {
		t.Errorf("Chrome.apk: %d bytes of %d, %v %q", len(got), len(apk), e.mode, e.xattrs)
	}
}
