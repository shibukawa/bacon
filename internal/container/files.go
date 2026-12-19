package container

import (
	"archive/tar"
	"encoding/json"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// Operations of FilesRequest.
const (
	FilesStat = "stat" // write a FileStat as JSON
	FilesGet  = "get"  // write a tar
	FilesPut  = "put"  // unpack a tar into a directory

	// Of the whole file system; Path is not used.
	FilesChanges = "changes" // write the []vfs.Change against the image as JSON (docker diff)
	FilesDiff    = "diff"    // write these changes as a layer tar (docker commit)
	FilesExport  = "export"  // write all files as a tar (docker export)
)

// runtimeFile reports the files that belong to the running container rather
// than to its file system, as bind mounts do in Docker: diffs leave them out.
func runtimeFile(p string) bool {
	switch p {
	case "/etc/hosts", "/etc/hostname", "/etc/resolv.conf", "/proc", "/dev", "/sys":
		return true
	}
	return false
}

// imageTree returns a new tree of the container's image. close releases it.
func (c *Container) imageTree() (root *vfs.Inode, close func(), err error) {
	var files []*os.File
	close = func() {
		for _, f := range files {
			f.Close()
		}
	}
	root = vfs.NewDir(vfs.NewFS(""), 0o755)
	for _, diff := range c.Spec.Image.Config.RootFS.DiffIDs {
		// Files of their own: the container's are read at offsets meanwhile.
		f, err := os.Open(filepath.Join(c.store, "layers", image.LayerName(diff)))
		if err != nil {
			close()
			return nil, nil, err
		}
		files = append(files, f)
		if err := vfs.ApplyLayerID(root, f, layerID(diff)); err != nil {
			close()
			return nil, nil, err
		}
	}
	return root, close, nil
}

// wholeTree carries out the requests about the whole file system.
func (c *Container) wholeTree(op string, out io.Writer) error {
	if op == FilesExport {
		tw := tar.NewWriter(out)
		if err := vfs.WriteTar(tw, c.Root); err != nil {
			return err
		}
		return tw.Close()
	}
	base, close, err := c.imageTree()
	if err != nil {
		return err
	}
	defer close()
	if op == FilesChanges {
		ch, err := vfs.Changes(base, c.Root, runtimeFile)
		if err != nil {
			return err
		}
		if ch == nil {
			ch = []vfs.Change{}
		}
		return json.NewEncoder(out).Encode(ch)
	}
	tw := tar.NewWriter(out)
	if _, err := vfs.WriteChanges(tw, base, c.Root, runtimeFile); err != nil {
		return err
	}
	return tw.Close()
}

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
	switch f.Op {
	case FilesChanges, FilesDiff, FilesExport:
		// Without bind mounts, which are not part of the container.
		return c.wholeTree(f.Op, out)
	}
	if !live {
		defer c.unmountBinds()
		if err := c.mountBinds(); err != nil {
			return err
		}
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
