package androidimg

import (
	"archive/tar"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"testing"
)

type desc struct {
	typ        byte
	mode       int64
	uid, gid   int
	link       string
	label, sum string
}

func (d desc) String() string {
	return fmt.Sprintf("%c %o %d:%d %q %q %s", d.typ, d.mode, d.uid, d.gid, d.link, d.label, d.sum)
}

// TestCompareRootfs assembles the root file system from the downloads and
// compares it with a rootfs.tar of convert.sh: ANDROIDIMG_SDK, ANDROIDIMG_CF
// (the zips), ANDROIDIMG_WORK and ANDROIDIMG_REF.
func TestCompareRootfs(t *testing.T) {
	sdk, cf, work, ref := os.Getenv("ANDROIDIMG_SDK"), os.Getenv("ANDROIDIMG_CF"), os.Getenv("ANDROIDIMG_WORK"), os.Getenv("ANDROIDIMG_REF")
	if sdk == "" || cf == "" || work == "" || ref == "" {
		t.Skip("ANDROIDIMG_SDK, ANDROIDIMG_CF, ANDROIDIMG_WORK and ANDROIDIMG_REF")
	}
	src, o, err := OpenSources(sdk, cf, work, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	src.Log = t.Logf
	tr, err := assemble(src)
	if err != nil {
		t.Fatal(err)
	}
	// Ours, through a tar as the store gets it.
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(tr.writeTar(pw, nil)) }()
	got := readTar(t, pr)
	rf, err := os.Open(ref)
	if err != nil {
		t.Fatal(err)
	}
	want := readTar(t, rf)
	kinds := map[string][]string{}
	for p, w := range want {
		g, ok := got[p]
		switch {
		case !ok:
			kinds["only in convert.sh's"] = append(kinds["only in convert.sh's"], p)
		case g == w:
		case g.sum != w.sum:
			kinds["contents"] = append(kinds["contents"], p+"\n   got  "+g.String()+"\n   want "+w.String())
		case w.label == "" && g.label != "":
			kinds["label kept (lost by sed -i there)"] = append(kinds["label kept (lost by sed -i there)"], p)
		default:
			kinds["attributes"] = append(kinds["attributes"], p+"\n   got  "+g.String()+"\n   want "+w.String())
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			kinds["only in ours"] = append(kinds["only in ours"], p)
		}
	}
	t.Logf("%d entries ours, %d convert.sh's", len(got), len(want))
	var ks []string
	for k := range kinds {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	for _, k := range ks {
		l := kinds[k]
		sort.Strings(l)
		t.Logf("== %s: %d", k, len(l))
		for i, p := range l {
			if i == 15 {
				t.Logf("   ...")
				break
			}
			t.Logf("   %s", p)
		}
	}
}

func readTar(t *testing.T, r io.Reader) map[string]desc {
	m := map[string]desc{}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return m
		}
		if err != nil {
			t.Fatal(err)
		}
		name := strings.TrimSuffix(strings.TrimPrefix(h.Name, "./"), "/")
		if name == "." {
			name = ""
		}
		d := desc{typ: h.Typeflag, mode: h.Mode & 0o7777, uid: h.Uid, gid: h.Gid, link: h.Linkname,
			label: strings.TrimRight(h.PAXRecords["SCHILY.xattr.security.selinux"], "\x00")}
		if h.Typeflag == tar.TypeSymlink {
			d.mode, d.uid, d.gid = 0o777, 0, 0
		}
		if h.Typeflag == tar.TypeReg {
			s := sha256.New()
			io.Copy(s, tr)
			d.sum = fmt.Sprintf("%x", s.Sum(nil))[:16]
		}
		m[name] = d
	}
}
