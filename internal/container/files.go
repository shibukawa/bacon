package container

import (
	"archive/tar"
	"encoding/json"
	"io"
	"os"
	"path"
	"strings"
	"time"

	"github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// Operations of FilesRequest.
const (
	FilesStat = "stat" // write a FileStat as JSON
	FilesGet  = "get"  // write a tar
	FilesPut  = "put"  // unpack a tar into a directory
)

// FilesRequest copies files into or out of a container (docker cp).
type FilesRequest struct {
	Op   string
	Path string
	// For FilesPut: see vfs.ImportOptions.KeepType, and whether the files
	// belong to the user of the container.
	KeepType, ToUser bool
}

// FileStat describes a file like the Docker API.
type FileStat struct {
	Name       string      `json:"name"`
	Size       int64       `json:"size"`
	Mode       os.FileMode `json:"mode"`
	Mtime      time.Time   `json:"mtime"`
	LinkTarget string      `json:"linkTarget"`
}

// Files carries out f. live says that the container runs; else nobody may use
// it meanwhile, and its bind mounts are mounted for that time.
func (c *Container) Files(f FilesRequest, live bool, in io.Reader, out io.Writer) error {
	if f.Op == FilesChanges || f.Op == FilesExport || f.Op == FilesLayer {
		return c.whole(f.Op, out)
	}
	if !live {
		c.setReadOnly(false) // after a run
		defer c.unmountBinds()
		if err := c.mountBinds(); err != nil {
			return err
		}
	}
	if !live && f.Op == FilesPut {
		c.setReadOnly(c.Spec.ReadOnlyRoot)
	}
	w := vfs.Walker{Root: c.Root}
	p := path.Clean("/" + f.Path)
	name := path.Base(p)
	contents := f.Path == "." || strings.HasSuffix(f.Path, "/.") // of a directory
	if contents {
		name = "."
	}
	// A link at the end stands for itself, unless the path asks for a directory.
	follow := f.Op == FilesPut || contents || strings.HasSuffix(f.Path, "/")
	n, err := w.Lookup(c.Root, p, follow)
	if err != nil {
		return err
	}
	if !n.IsDir() && (follow || f.Op == FilesPut) {
		return linux.ENOTDIR
	}
	switch f.Op {
	case FilesStat:
		st := FileStat{Name: name, Size: n.Size(), Mode: vfs.FileMode(n.Mode), Mtime: n.Mtime}
		if n.IsSymlink() {
			st.LinkTarget = c.linkTarget(p, n)
		}
		return json.NewEncoder(out).Encode(st)
	case FilesGet:
		tw := tar.NewWriter(out)
		if err := vfs.Export(tw, n, name); err != nil {
			return err
		}
		return tw.Close()
	case FilesPut:
		o := vfs.ImportOptions{KeepType: f.KeepType}
		if f.ToUser {
			uid, gid, _, err := c.resolveUser(c.defaultUser())
			if err != nil {
				return err
			}
			o.Owner = &[2]uint32{uid, gid}
		}
		if live {
			o.Notify = c.K.HostChanged
		}
		return vfs.Import(w, n, in, o)
	}
	return linux.EINVAL
}

// linkTarget returns the absolute path that the link n at p leads to.
func (c *Container) linkTarget(p string, n *vfs.Inode) string {
	w := vfs.Walker{Root: c.Root}
	if _, dir, name, err := w.LookupEntry(c.Root, p, true); err == nil && dir != nil {
		return path.Join(w.Path(dir), name)
	}
	if t := n.Link(); path.IsAbs(t) {
		return path.Clean(t)
	}
	return path.Join(path.Dir(p), n.Link())
}
