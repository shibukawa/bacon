package androidfs

import (
	"archive/tar"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"testing"
)

// entryOf is what is compared of a file: type and mode, owner, link,
// label, contents.
func describeTar(h *tar.Header, body io.Reader) string {
	sum := ""
	if h.Typeflag == tar.TypeReg {
		s := sha256.New()
		io.Copy(s, body)
		sum = fmt.Sprintf("%x", s.Sum(nil))[:16]
	}
	mode := fs.FileMode(h.Mode & 0o777)
	if h.Mode&0o4000 != 0 {
		mode |= fs.ModeSetuid
	}
	if h.Mode&0o2000 != 0 {
		mode |= fs.ModeSetgid
	}
	if h.Mode&0o1000 != 0 {
		mode |= fs.ModeSticky
	}
	if h.Typeflag == tar.TypeSymlink { // debugfs makes them anew
		mode, h.Uid, h.Gid = 0o777, 0, 0
	}
	return fmt.Sprintf("%c %o %d:%d %q %q %s", h.Typeflag, uint32(mode), h.Uid, h.Gid, h.Linkname, strings.TrimRight(h.PAXRecords["SCHILY.xattr.security.selinux"], "\x00"), sum)
}

func describeNode(f FS, n *Node) string {
	t := byte('0')
	switch {
	case n.Mode.IsDir():
		t = '5'
	case n.Mode&fs.ModeSymlink != 0:
		t = '2'
	}
	sum := ""
	if n.Mode.IsRegular() {
		r, err := f.Open(n)
		if err != nil {
			return "open: " + err.Error()
		}
		s := sha256.New()
		io.Copy(s, io.NewSectionReader(r, 0, n.Size))
		sum = fmt.Sprintf("%x", s.Sum(nil))[:16]
	}
	mode := n.Mode & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
	uid, gid := n.UID, n.GID
	if t == '2' {
		mode, uid, gid = 0o777, 0, 0
	}
	return fmt.Sprintf("%c %o %d:%d %q %q %s", t, uint32(mode), uid, gid, n.Link, strings.TrimRight(string(n.Xattrs["security.selinux"]), "\x00"), sum)
}

// TestCompareImage compares an image's file system with a tar of it, made
// by debugfs and labels.py: ANDROIDFS_IMG and ANDROIDFS_TAR.
func TestCompareImage(t *testing.T) {
	img, tr := os.Getenv("ANDROIDFS_IMG"), os.Getenv("ANDROIDFS_TAR")
	if img == "" || tr == "" {
		t.Skip("ANDROIDFS_IMG and ANDROIDFS_TAR")
	}
	want := map[string]string{}
	tf, err := os.Open(tr)
	if err != nil {
		t.Fatal(err)
	}
	r := tar.NewReader(tf)
	for {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		name := strings.TrimSuffix(strings.TrimPrefix(h.Name, "./"), "/")
		if name == "." {
			name = ""
		}
		want[name] = describeTar(h, r)
	}
	// super:FILE:PARTITION is a partition of a (sparse) super image.
	var src io.ReaderAt
	if rest, ok := strings.CutPrefix(img, "super:"); ok {
		file, part, _ := strings.Cut(rest, ":")
		f, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		var disk io.ReaderAt = f
		if IsSparse(f) {
			if disk, err = OpenSparse(f); err != nil {
				t.Fatal(err)
			}
		}
		parts, err := Super(disk)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range parts {
			if p.Name == part {
				src = p
			}
		}
		if src == nil {
			t.Fatalf("no partition %s", part)
		}
	} else {
		f, err := os.Open(img)
		if err != nil {
			t.Fatal(err)
		}
		src = f
	}
	fsys, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	seen, bad := 0, 0
	err = Walk(fsys, func(p string, n *Node) error {
		seen++
		got := describeNode(fsys, n)
		if w, ok := want[p]; !ok {
			if bad++; bad < 20 {
				t.Errorf("%s: not in the tar (%s)", p, got)
			}
		} else if w != got {
			if bad++; bad < 20 {
				t.Errorf("%s:\n got %s\nwant %s", p, got, w)
			}
		}
		delete(want, p)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for p := range want {
		if bad++; bad < 40 {
			t.Errorf("%s: only in the tar", p)
		}
	}
	t.Logf("%d nodes, %d differences", seen, bad)
}
