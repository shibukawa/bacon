package vfs

import (
	"testing"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// fakeRemote serves a directory "d" with a file "f" and a link "l" to it,
// "denied" (EACCES), and nothing else. It counts what it is asked, and
// remembers the caller of the last lookup.
type fakeRemote struct {
	fs      *FS
	files   map[string]*Inode
	lookups int
	caller  Caller
}

func (r *fakeRemote) Lookup(c Caller, dir *Inode, name string) (*Inode, error) {
	r.lookups++
	r.caller = c
	if name == "denied" {
		return nil, EACCES
	}
	if n := r.files[name]; n != nil {
		dir.CacheChild(name, n)
		return n, nil
	}
	return nil, ENOENT
}

func (r *fakeRemote) Readlink(c Caller, n *Inode) (string, error) { return "f", nil }

type remoteSize int64

func (s remoteSize) Size() int64 { return int64(s) }

func TestRemoteLookup(t *testing.T) {
	root := NewDir(NewFS(""), 0o755)
	r := &fakeRemote{fs: NewFS(""), files: map[string]*Inode{}}
	r.fs.Remote = r
	mnt := NewDir(r.fs, 0o755)
	mnt.Mtime = time.Unix(1, 0)
	mnt.Nlink = 2
	d := NewDir(r.fs, 0o755)
	f := NewInode(r.fs, S_IFREG|0o644)
	f.Remote = remoteSize(42)
	l := NewInode(r.fs, S_IFLNK|0o777)
	r.files["d"], r.files["f"], r.files["l"] = d, f, l
	at := NewInode(root.FS, S_IFDIR|0o755)
	root.SetChild("mnt", at)
	Mount(at, mnt)

	s := &stranger{}
	w := Walker{Root: root, Caller: s}
	n, err := w.Lookup(root, "/mnt/l", true)
	if err != nil || n != f {
		t.Fatalf("lookup through a remote link: %v %v", n, err)
	}
	if r.caller != Caller(s) {
		t.Errorf("the remote was not asked for the caller: %v", r.caller)
	}
	if n.Size() != 42 {
		t.Errorf("size of a remote file: %d", n.Size())
	}
	if _, err := w.Lookup(root, "/mnt/denied/x", true); err != EACCES {
		t.Errorf("an error of the remote: %v", err)
	}
	if _, err := w.Lookup(root, "/mnt/none", true); err != ENOENT {
		t.Errorf("a name the remote does not have: %v", err)
	}
	if dir, name, c, err := w.LookupParent(root, "/mnt/none"); err != nil || dir != mnt || name != "none" || c != nil {
		t.Errorf("LookupParent of a new name: %v %q %v %v", dir, name, c, err)
	}
	if _, _, _, err := w.LookupParent(root, "/mnt/denied"); err != EACCES {
		t.Errorf("LookupParent of a name the remote refuses: %v", err)
	}
	if p, _, err := w.Canonical(root, "/", "/mnt/d"); err != nil || p != "/mnt/d" {
		t.Errorf("Canonical: %q %v", p, err)
	}
	if w.Path(d) != "/mnt/d" {
		t.Errorf("path of a remote directory: %q", w.Path(d))
	}
	// What is cached is listed without asking; caching changes no
	// attribute of the directory, which are the remote's.
	asked := r.lookups
	if names := mnt.Names(); len(names) != 3 || r.lookups != asked {
		t.Errorf("Names: %v, %d lookups", names, r.lookups-asked)
	}
	if mnt.Nlink != 2 || !mnt.Mtime.Equal(time.Unix(1, 0)) || d.Parent != mnt {
		t.Errorf("a cached entry changed the directory: nlink %d mtime %v", mnt.Nlink, mnt.Mtime)
	}
	if mnt.Child("f") != f || r.caller != nil {
		t.Errorf("Child asks the remote for the kernel")
	}
	if mnt.UncacheChild("f") != f || mnt.Cached("f") != nil {
		t.Errorf("UncacheChild")
	}
}
