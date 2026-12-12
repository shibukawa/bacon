//go:build windows

package build

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/moby/buildkit/solver/pb"
	"github.com/moby/patternmatcher"
	mode "github.com/tonistiigi/dchapes-mode"
	"github.com/ulikunitz/xz"

	"github.com/shibukawa/tct/internal/linux"
	"github.com/shibukawa/tct/internal/vfs"
)

// The semantics below follow buildkit/solver/llbsolver/file and fsutil/copy,
// transferred from host directories to vfs trees.

type owner struct{ uid, gid uint32 }

// pathErr reports a failed operation on a path in an image. Clients look for
// the Linux message of missing files, which Windows words differently.
func pathErr(op, p string, err error) error {
	if e, ok := err.(linux.Errno); ok {
		err = errno(e)
	}
	return &os.PathError{Op: op, Path: p, Err: err}
}

type errno linux.Errno

func (e errno) Error() string {
	switch linux.Errno(e) {
	case linux.ENOENT:
		return "no such file or directory"
	case linux.ENOTDIR:
		return "not a directory"
	case linux.EISDIR:
		return "is a directory"
	case linux.EEXIST:
		return "file exists"
	case linux.ELOOP:
		return "too many levels of symbolic links"
	}
	return linux.Errno(e).Error()
}

func (e errno) Is(target error) bool {
	return target == os.ErrNotExist && linux.Errno(e) == linux.ENOENT || target == os.ErrExist && linux.Errno(e) == linux.EEXIST
}

// realPath resolves the symlinks in p within root. Components after the first
// missing one are kept as they are. Without follow, the last component is
// not resolved.
func realPath(root *vfs.Inode, p string, follow bool) (string, error) {
	cur, rest := "/", strings.Split(strings.Trim(path.Clean("/"+p), "/"), "/")
	for links := 0; len(rest) > 0; {
		c := rest[0]
		rest = rest[1:]
		switch c {
		case "", ".":
			continue
		case "..":
			cur = path.Dir(cur)
			continue
		}
		next := path.Join(cur, c)
		n := at(root, next)
		if n != nil && n.IsSymlink() && (follow || len(rest) > 0) {
			if links++; links > 255 {
				return "", pathErr("resolve", p, linux.ELOOP)
			}
			t := n.Link()
			if strings.HasPrefix(t, "/") {
				cur = "/"
			}
			rest = append(strings.Split(t, "/"), rest...)
			continue
		}
		cur = next
	}
	return cur, nil
}

// at returns the node at a path without symlinks, or nil.
func at(root *vfs.Inode, p string) *vfs.Inode {
	n := root
	for _, c := range strings.Split(p, "/") {
		if c == "" {
			continue
		}
		if n == nil || !n.IsDir() {
			return nil
		}
		n = n.Child(c)
	}
	return n
}

// place puts n at a path whose parent must exist.
func place(root *vfs.Inode, p string, n *vfs.Inode) error {
	if p == "/" {
		return pathErr("create", p, linux.EEXIST)
	}
	dir := at(root, path.Dir(p))
	if dir == nil {
		return pathErr("create", p, linux.ENOENT)
	}
	if !dir.IsDir() {
		return pathErr("create", p, linux.ENOTDIR)
	}
	dir.SetChild(path.Base(p), n)
	return nil
}

func setTime(n *vfs.Inode, tm *time.Time) {
	if tm != nil {
		n.Mtime, n.Atime, n.Ctime = *tm, *tm, *tm
	}
}

// mkdirAll creates p (symlink-free) and returns the new directories.
func mkdirAll(root *vfs.Inode, p string, perm uint32, o *owner, tm *time.Time) ([]*vfs.Inode, error) {
	if n := at(root, p); n != nil {
		if !n.IsDir() {
			return nil, pathErr("mkdir", p, linux.ENOTDIR)
		}
		return nil, nil
	}
	created, err := mkdirAll(root, path.Dir(p), perm, o, tm)
	if err != nil {
		return nil, err
	}
	d := vfs.NewInode(root.FS, linux.S_IFDIR|perm&0o7777)
	if o != nil {
		d.UID, d.GID = o.uid, o.gid
	}
	if err := place(root, p, d); err != nil {
		return nil, err
	}
	return append(created, d), nil
}

// fixTimes sets the times of created directories once they are filled.
func fixTimes(dirs []*vfs.Inode, tm *time.Time) {
	for _, d := range dirs {
		setTime(d, tm)
	}
}

func timestamp(ts int64) *time.Time {
	if ts == -1 {
		return nil
	}
	tm := time.Unix(ts/1e9, ts%1e9)
	return &tm
}

func doMkdir(root *vfs.Inode, a *pb.FileActionMkDir, o *owner) error {
	p, err := realPath(root, a.Path, true)
	if err != nil {
		return err
	}
	if !a.MakeParents {
		if at(root, p) != nil {
			return nil
		}
		if at(root, path.Dir(p)) == nil {
			return pathErr("mkdir", a.Path, linux.ENOENT)
		}
	}
	tm := timestamp(a.Timestamp)
	created, err := mkdirAll(root, p, uint32(a.Mode)&0o777, o, tm)
	fixTimes(created, tm)
	return err
}

func doMkfile(root *vfs.Inode, a *pb.FileActionMkFile, o *owner) error {
	p, err := realPath(root, a.Path, true)
	if err != nil {
		return err
	}
	if old := at(root, p); old != nil && old.IsDir() {
		return pathErr("mkfile", a.Path, linux.EISDIR)
	}
	n := newFile(root.FS, a.Data, uint32(a.Mode)&0o777)
	if o != nil {
		n.UID, n.GID = o.uid, o.gid
	}
	setTime(n, timestamp(a.Timestamp))
	return place(root, p, n)
}

// newFile makes an in-memory file.
func newFile(fs *vfs.FS, data []byte, perm uint32) *vfs.Inode {
	n := vfs.NewInode(fs, linux.S_IFREG|perm)
	d := &vfs.MemData{}
	d.WriteAt(data, 0)
	n.Data = d
	return n
}

func doSymlink(root *vfs.Inode, a *pb.FileActionSymlink, o *owner) error {
	p, err := realPath(root, a.Newpath, true)
	if err != nil {
		return err
	}
	if at(root, p) != nil {
		return pathErr("symlink", a.Newpath, linux.EEXIST)
	}
	n := vfs.NewInode(root.FS, linux.S_IFLNK|0o777)
	n.Target = a.Oldpath
	if o != nil {
		n.UID, n.GID = o.uid, o.gid
	}
	setTime(n, timestamp(a.Timestamp))
	return place(root, p, n)
}

func doRm(root *vfs.Inode, a *pb.FileActionRm) error {
	paths := []string{a.Path}
	if a.AllowWildcard {
		var err error
		if paths, err = wildcards(root, cleanPath(a.Path), false); err != nil {
			return err
		}
	}
	for _, p := range paths {
		p = path.Clean("/" + p)
		if p == "/" {
			return errors.New("cannot remove the root directory")
		}
		dir, err := realPath(root, path.Dir(p), true)
		if err != nil {
			return err
		}
		d := at(root, dir)
		if d == nil || !d.IsDir() || d.Child(path.Base(p)) == nil {
			if a.AllowNotFound {
				continue
			}
			return pathErr("rm", p, linux.ENOENT)
		}
		d.RemoveChild(path.Base(p))
	}
	return nil
}

// cleanPath makes p absolute and keeps a trailing "/" or "/.".
func cleanPath(p string) string {
	q := path.Clean("/" + p)
	switch {
	case q == "/":
		return q
	case strings.HasSuffix(p, "/."):
		return q + "/."
	case strings.HasSuffix(p, "/"):
		return q + "/"
	}
	return q
}

func hasWildcards(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '*', '?', '[':
			return true
		}
	}
	return false
}

// wildcards expands a pattern to the matching paths.
func wildcards(root *vfs.Inode, p string, follow bool) ([]string, error) {
	parts := strings.Split(strings.Trim(path.Clean("/"+p), "/"), "/")
	i := 0
	for i < len(parts) && !hasWildcards(parts[i]) {
		i++
	}
	if i == len(parts) {
		return []string{p}, nil
	}
	prefix := "/" + strings.Join(parts[:i], "/")
	base, err := realPath(root, prefix, follow)
	if err != nil {
		return nil, err
	}
	dir := at(root, base)
	if dir == nil || !dir.IsDir() {
		return nil, pathErr("lstat", prefix, linux.ENOENT)
	}
	pattern := strings.Join(parts[i:], "/")
	if _, err := path.Match(pattern, ""); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	var out []string
	var walk func(d *vfs.Inode, rel string)
	walk = func(d *vfs.Inode, rel string) {
		for _, name := range d.Names() {
			c, crel := d.Child(name), path.Join(rel, name)
			if ok, _ := path.Match(pattern, crel); ok {
				out = append(out, path.Join(base, crel))
			} else if c.IsDir() {
				walk(c, crel)
			}
		}
	}
	walk(dir, "")
	return out, nil
}

// sources expands the source path of a copy.
func sources(root *vfs.Inode, a *pb.FileActionCopy) ([]string, error) {
	src := cleanPath(a.Src)
	if !a.AllowWildcard {
		return []string{src}, nil
	}
	m, err := wildcards(root, src, a.FollowSymlink)
	if err != nil {
		return nil, err
	}
	if len(m) == 0 && !a.AllowEmptyWildcard {
		return nil, fmt.Errorf("%s not found", src)
	}
	return m, nil
}

type copier struct {
	ctx              context.Context
	src, dst         *vfs.Inode
	a                *pb.FileActionCopy
	owner            *owner
	modeSet          *mode.Set
	time             *time.Time
	include, exclude *patternmatcher.PatternMatcher
	inodes           map[*vfs.Inode]*vfs.Inode // hard links
	parents          []copyParent
}

// copyParent is a source directory being walked. If it does not match the
// patterns itself, it is only created once something below it does.
type copyParent struct {
	src, dst *vfs.Inode
	path     string // of dst
	created  bool
}

func newCopier(ctx context.Context, src, dst *vfs.Inode, a *pb.FileActionCopy, o *owner) (*copier, error) {
	c := &copier{ctx: ctx, src: src, dst: dst, a: a, owner: o, time: timestamp(a.Timestamp), inodes: map[*vfs.Inode]*vfs.Inode{}}
	var err error
	if a.ModeStr != "" {
		ms, err := mode.ParseWithUmask(a.ModeStr, 0)
		if err != nil {
			return nil, err
		}
		c.modeSet = &ms
	}
	if len(a.IncludePatterns) > 0 {
		if c.include, err = patternmatcher.New(a.IncludePatterns); err != nil {
			return nil, fmt.Errorf("invalid include patterns %q: %w", a.IncludePatterns, err)
		}
	}
	if len(a.ExcludePatterns) > 0 {
		if c.exclude, err = patternmatcher.New(a.ExcludePatterns); err != nil {
			return nil, fmt.Errorf("invalid exclude patterns %q: %w", a.ExcludePatterns, err)
		}
	}
	return c, nil
}

// doCopy runs a copy action on t. Temporary data is registered with t.
func (e *Engine) doCopy(ctx context.Context, src *vfs.Inode, t *tree, a *pb.FileActionCopy, o *owner) error {
	dest := cleanPath(a.Dest)
	if !a.CreateDestPath {
		p, err := realPath(t.root, dest, true)
		if err != nil {
			return err
		}
		if at(t.root, path.Dir(p)) == nil {
			return fmt.Errorf("failed to stat %s: %w", a.Dest, pathErr("lstat", path.Dir(p), linux.ENOENT))
		}
	}
	srcs, err := sources(src, a)
	if err != nil {
		return err
	}
	for _, s := range srcs {
		if a.AttemptUnpackDockerCompatibility {
			ok, err := e.unpack(src, s, t, dest, o, timestamp(a.Timestamp))
			if err != nil {
				return err
			}
			if ok {
				continue
			}
		}
		c, err := newCopier(ctx, src, t.root, a, o)
		if err != nil {
			return err
		}
		if err := c.run(s, dest); err != nil {
			return err
		}
	}
	return nil
}

func (c *copier) dirPerm() uint32 {
	if c.a.ModeStr == "" && c.a.Mode != -1 {
		return uint32(c.a.Mode)
	}
	return 0o755
}

func (c *copier) run(src, dst string) error {
	ensure := dst
	if d, f := path.Split(dst); f != "" && f != "." {
		ensure = d
	}
	p, err := realPath(c.dst, ensure, true)
	if err != nil {
		return err
	}
	created, err := mkdirAll(c.dst, p, c.dirPerm(), c.owner, c.time)
	if err != nil {
		return err
	}
	defer func() { fixTimes(created, c.time) }()

	if dst, err = realPath(c.dst, path.Clean(dst), true); err != nil {
		return err
	}
	from, err := realPath(c.src, src, c.a.FollowSymlink)
	if err != nil {
		return err
	}
	sn := at(c.src, from)
	if sn == nil {
		return pathErr("lstat", src, linux.ENOENT)
	}
	dn := at(c.dst, dst)
	if (!c.a.DirCopyContents && sn.IsDir() && dn != nil) || (!sn.IsDir() && dn != nil && dn.IsDir()) {
		dst = path.Join(dst, path.Base(path.Clean(src)))
	}
	target := path.Dir(dst)
	if c.a.DirCopyContents && sn.IsDir() && dn == nil {
		target = dst
	}
	more, err := mkdirAll(c.dst, target, c.dirPerm(), c.owner, c.time)
	if err != nil {
		return err
	}
	created = append(created, more...)
	return c.copy(sn, "", dst, false, patternmatcher.MatchInfo{}, patternmatcher.MatchInfo{})
}

// match applies the include and exclude patterns to a path below the source.
func (c *copier) match(rel string, pi, pe patternmatcher.MatchInfo) (include, excluded bool, mi, me patternmatcher.MatchInfo, err error) {
	include = true
	if rel == "" {
		return
	}
	if c.include != nil {
		if include, mi, err = c.include.MatchesUsingParentResults(rel, pi); err != nil {
			return
		}
	}
	if c.exclude != nil {
		if excluded, me, err = c.exclude.MatchesUsingParentResults(rel, pe); err != nil {
			return
		}
		include = include && !excluded
	}
	return
}

// descend reports whether a directory can contain matches.
func (c *copier) descend(excluded bool) bool { return !excluded || c.exclude.Exclusions() }

// copy copies sn to the symlink-free path dst. rel is sn's path below the
// source directory. overwrite updates the metadata of existing directories.
func (c *copier) copy(sn *vfs.Inode, rel, dst string, overwrite bool, pi, pe patternmatcher.MatchInfo) error {
	if c.ctx.Err() != nil {
		return context.Cause(c.ctx)
	}
	include, excluded, mi, me, err := c.match(rel, pi, pe)
	if err != nil {
		return err
	}
	if !include && !sn.IsDir() {
		return nil
	}
	if include {
		if dn := at(c.dst, dst); c.a.AlwaysReplaceExistingDestPaths && dn != nil && dst != "/" && !(sn.IsDir() && dn.IsDir()) {
			at(c.dst, path.Dir(dst)).RemoveChild(path.Base(dst))
		}
		for i := range c.parents {
			p := &c.parents[i]
			if p.dst != nil {
				continue
			}
			if p.dst, p.created, err = c.makeDir(p.path, p.src, overwrite); err != nil {
				return err
			}
		}
	}
	if sn.IsDir() {
		var before time.Time
		self := copyParent{src: sn, path: dst}
		if include {
			if dn := at(c.dst, dst); dn != nil {
				before = dn.Mtime
			}
			if self.dst, self.created, err = c.makeDir(dst, sn, overwrite); err != nil {
				return err
			}
		}
		c.parents = append(c.parents, self)
		if c.descend(excluded) {
			for _, name := range sn.Names() {
				if err := c.copy(sn.Child(name), path.Join(rel, name), path.Join(dst, name), true, mi, me); err != nil {
					return err
				}
			}
		}
		self = c.parents[len(c.parents)-1]
		c.parents = c.parents[:len(c.parents)-1]
		switch {
		case self.dst == nil:
		case self.created || include && overwrite:
			c.copyInfo(sn, self.dst)
		case include && c.time != nil:
			setTime(self.dst, c.time)
		case include:
			setTime(self.dst, &before)
		}
		return nil
	}
	if dn := at(c.dst, dst); dn != nil && dn.IsDir() {
		return fmt.Errorf("cannot replace to directory %s with file", dst)
	}
	if l := c.inodes[sn]; l != nil {
		l.Nlink++
		return place(c.dst, dst, l)
	}
	n := vfs.NewInode(c.dst.FS, sn.Mode)
	n.Data, n.Target, n.Rdev = sn.Data, sn.Target, sn.Rdev // file data is immutable here
	c.copyInfo(sn, n)
	if sn.Nlink > 1 {
		c.inodes[sn] = n
	}
	return place(c.dst, dst, n)
}

func (c *copier) makeDir(p string, sn *vfs.Inode, overwrite bool) (*vfs.Inode, bool, error) {
	dn := at(c.dst, p)
	if dn == nil {
		dn = vfs.NewInode(c.dst.FS, sn.Mode)
		return dn, true, place(c.dst, p, dn)
	}
	if !dn.IsDir() {
		return nil, false, fmt.Errorf("cannot copy to non-directory: %s", p)
	}
	if overwrite {
		dn.Mode = sn.Mode
	}
	return dn, false, nil
}

// goMode and unixPerm convert the permission bits of a Linux mode.
func goMode(m uint32) os.FileMode {
	g := os.FileMode(m & 0o777)
	if m&0o4000 != 0 {
		g |= os.ModeSetuid
	}
	if m&0o2000 != 0 {
		g |= os.ModeSetgid
	}
	if m&0o1000 != 0 {
		g |= os.ModeSticky
	}
	if m&linux.S_IFMT == linux.S_IFDIR {
		g |= os.ModeDir
	}
	return g
}

func unixPerm(g os.FileMode) uint32 {
	m := uint32(g.Perm())
	if g&os.ModeSetuid != 0 {
		m |= 0o4000
	}
	if g&os.ModeSetgid != 0 {
		m |= 0o2000
	}
	if g&os.ModeSticky != 0 {
		m |= 0o1000
	}
	return m
}

func (c *copier) copyInfo(sn, dn *vfs.Inode) {
	dn.UID, dn.GID = sn.UID, sn.GID
	if c.owner != nil {
		dn.UID, dn.GID = c.owner.uid, c.owner.gid
	}
	dn.Mode = sn.Mode
	if !sn.IsSymlink() {
		perm := sn.Mode & 0o7777
		if c.modeSet != nil {
			perm = unixPerm(c.modeSet.Apply(goMode(sn.Mode)))
		} else if c.a.Mode != -1 {
			perm = uint32(c.a.Mode) & 0o7777
		}
		dn.Mode = sn.Mode&linux.S_IFMT | perm
	}
	if len(sn.Xattr) > 0 {
		dn.Xattr = map[string][]byte{}
		for k, v := range sn.Xattr {
			dn.Xattr[k] = v
		}
	}
	tm := sn.Mtime
	if c.time != nil {
		tm = *c.time
	}
	setTime(dn, &tm)
}

// ---- archives (ADD) ----

// decompress returns the contents of a possibly compressed stream.
func decompress(r io.Reader) (io.Reader, error) {
	br := bufio.NewReader(r)
	magic, _ := br.Peek(6)
	switch {
	case bytes.HasPrefix(magic, []byte{0x1f, 0x8b, 0x08}):
		return gzip.NewReader(br)
	case bytes.HasPrefix(magic, []byte("BZh")):
		return bzip2.NewReader(br), nil
	case bytes.HasPrefix(magic, []byte{0xfd, '7', 'z', 'X', 'Z', 0}):
		return xz.NewReader(br)
	case bytes.HasPrefix(magic, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		return zstd.NewReader(br, zstd.WithDecoderConcurrency(1))
	}
	return br, nil
}

// unpack extracts src into the directory dest if it is an archive.
func (e *Engine) unpack(srcRoot *vfs.Inode, src string, t *tree, dest string, o *owner, tm *time.Time) (bool, error) {
	p, err := realPath(srcRoot, src, true)
	if err != nil {
		return false, err
	}
	n := at(srcRoot, p)
	if n == nil || !n.IsReg() || n.Data == nil {
		return false, nil
	}
	open := func() (io.Reader, error) { return decompress(io.NewSectionReader(n.Data, 0, n.Size())) }
	r, err := open()
	if err != nil {
		return false, nil
	}
	if _, err := tar.NewReader(r).Next(); err != nil {
		return false, nil
	}
	// The new files refer to ranges of the unpacked tar until the layer is
	// written.
	f, err := os.CreateTemp(filepath.Join(e.Store.Root, "tmp"), "add-*")
	if err != nil {
		return false, err
	}
	t.files = append(t.files, f)
	t.tmp = append(t.tmp, f.Name())
	if r, err = open(); err != nil {
		return false, err
	}
	if _, err := io.Copy(f, r); err != nil {
		return false, fmt.Errorf("unpack %s: %w", src, err)
	}
	d, err := realPath(t.root, dest, true)
	if err != nil {
		return false, err
	}
	created, err := mkdirAll(t.root, d, 0o755, o, tm)
	if err != nil {
		return false, err
	}
	var chown func(*vfs.Inode)
	if o != nil {
		chown = func(n *vfs.Inode) { n.UID, n.GID = o.uid, o.gid }
	}
	if err := vfs.Extract(at(t.root, d), f, chown); err != nil {
		return false, fmt.Errorf("unpack %s: %w", src, err)
	}
	fixTimes(created, tm)
	return true, nil
}

// ---- owners ----

// findOwner resolves --chown against /etc/passwd and /etc/group of the trees
// returned by input.
func findOwner(o *pb.ChownOpt, input func(i int64) (*vfs.Inode, error)) (*owner, error) {
	if o == nil {
		return nil, nil
	}
	var out owner
	find := func(u *pb.NamedUserOpt, file string, fn func(f []string)) error {
		root, err := input(u.Input)
		if err != nil {
			return err
		}
		p, err := realPath(root, file, true)
		if err != nil {
			return err
		}
		n := at(root, p)
		if n == nil || n.Data == nil {
			return nil
		}
		sc := bufio.NewScanner(io.NewSectionReader(n.Data, 0, n.Size()))
		for sc.Scan() {
			if f := strings.Split(sc.Text(), ":"); len(f) >= 3 && f[0] == u.Name {
				fn(f)
				break
			}
		}
		return sc.Err()
	}
	id := func(s string) uint32 { v, _ := strconv.ParseUint(s, 10, 32); return uint32(v) }
	if o.User != nil {
		switch u := o.User.User.(type) {
		case *pb.UserOpt_ByID:
			out.uid, out.gid = u.ByID, u.ByID
		case *pb.UserOpt_ByName:
			if err := find(u.ByName, "/etc/passwd", func(f []string) {
				out.uid = id(f[2])
				if len(f) > 3 {
					out.gid = id(f[3])
				}
			}); err != nil {
				return nil, err
			}
		}
	}
	if o.Group != nil {
		switch g := o.Group.User.(type) {
		case *pb.UserOpt_ByID:
			out.gid = g.ByID
		case *pb.UserOpt_ByName:
			if err := find(g.ByName, "/etc/group", func(f []string) { out.gid = id(f[2]) }); err != nil {
				return nil, err
			}
		}
	}
	return &out, nil
}

// ---- content hashes ----

// fileHash returns the hash of a file's contents, remembering those of
// files in layers.
func (e *Engine) fileHash(d vfs.Data) (string, error) {
	if d == nil {
		return "", nil
	}
	var key blobKey
	if b, ok := d.(*vfs.BlobData); ok {
		if f, ok := b.R.(*os.File); ok {
			key = blobKey{f.Name(), b.Off, b.N}
			e.mu.Lock()
			h := e.hashes[key]
			e.mu.Unlock()
			if h != "" {
				return h, nil
			}
		}
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(d, 0, d.Size())); err != nil {
		return "", err
	}
	s := hex.EncodeToString(h.Sum(nil))
	if key.layer != "" {
		e.mu.Lock()
		e.hashes[key] = s
		e.mu.Unlock()
	}
	return s, nil
}

// hashTree writes a description of the tree at p to w, ignoring times. c
// filters the paths.
func (e *Engine) hashTree(w io.Writer, root *vfs.Inode, p string, c *copier) error {
	var walk func(n *vfs.Inode, rel string, pi, pe patternmatcher.MatchInfo) error
	walk = func(n *vfs.Inode, rel string, pi, pe patternmatcher.MatchInfo) error {
		include, excluded, mi, me, err := c.match(rel, pi, pe)
		if err != nil {
			return err
		}
		if include {
			sum := ""
			if n.IsReg() {
				if sum, err = e.fileHash(n.Data); err != nil {
					return err
				}
			}
			fmt.Fprintf(w, "%q %o %d %d %d %q %s %q\n", rel, n.Mode, n.UID, n.GID, n.Rdev, n.Target, sum, n.Xattr)
		}
		if n.IsDir() && c.descend(excluded) {
			for _, name := range n.Names() {
				if err := walk(n.Child(name), path.Join(rel, name), mi, me); err != nil {
					return err
				}
			}
		}
		return nil
	}
	n := at(root, p)
	if n == nil {
		fmt.Fprintln(w, "missing")
		return nil
	}
	return walk(n, "", patternmatcher.MatchInfo{}, patternmatcher.MatchInfo{})
}

// hashSources identifies the files a copy action reads.
func (e *Engine) hashSources(ctx context.Context, root *vfs.Inode, a *pb.FileActionCopy) (string, error) {
	h := sha256.New()
	c, err := newCopier(ctx, root, nil, a, nil)
	if err != nil {
		return "", err
	}
	for _, r := range a.RequiredPaths {
		if p, err := realPath(root, r, true); err != nil || at(root, p) == nil {
			return "", fmt.Errorf("%q: not found", r)
		}
	}
	srcs, err := sources(root, a)
	if err != nil {
		return "", err
	}
	for _, s := range srcs {
		p, err := realPath(root, s, a.FollowSymlink || a.AttemptUnpackDockerCompatibility)
		if err != nil {
			return "", err
		}
		if at(root, p) == nil {
			return "", fmt.Errorf("%q: not found", path.Clean(s))
		}
		fmt.Fprintf(h, "source %q\n", path.Base(path.Clean(s)))
		if err := e.hashTree(h, root, p, c); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
