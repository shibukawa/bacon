package container

import (
	"archive/tar"
	"encoding/json"
	"fmt"
	"io"
	"path"

	"github.com/shibukawa/bacon/internal/vfs"
)

// Operations of FilesRequest on the whole file system.
const (
	FilesChanges = "changes" // write a list of vfs.Change as JSON (docker diff)
	FilesExport  = "export"  // write all files as a tar (docker export)
	FilesLayer   = "layer"   // write the changes as an image layer (docker commit)
)

// whole carries out the operations on the whole file system.
func (c *Container) whole(op string, out io.Writer) error {
	if op == FilesExport {
		tw := tar.NewWriter(out)
		if err := vfs.WriteTar(tw, c.Root); err != nil {
			return err
		}
		return tw.Close()
	}
	base, err := c.imageTree()
	if err != nil {
		return err
	}
	s := vfs.SnapshotOf(base, c.Root)
	if op == FilesChanges {
		return json.NewEncoder(out).Encode(s.Changes(c.notOwn))
	}
	tw := tar.NewWriter(out)
	if _, err := s.WriteDiff(tw, c.notOwn); err != nil {
		return err
	}
	return tw.Close()
}

// imageTree is the file system of the image, as the container got it.
func (c *Container) imageTree() (*vfs.Inode, error) {
	root := vfs.NewDir(vfs.NewFS(""), 0o755)
	for i, f := range c.layers {
		// Not f itself, whose position another call may be using.
		diff := c.Spec.Image.Config.RootFS.DiffIDs[i]
		if err := vfs.ApplyLayerID(root, f.NewReader(), layerID(diff)); err != nil {
			return nil, fmt.Errorf("layer %s: %w", diff, err)
		}
	}
	return root, nil
}

// notOwn reports whether path p is not of the container itself: bacon makes
// it, or something is mounted there.
func (c *Container) notOwn(p string) bool {
	switch p {
	case "/proc", "/dev", "/sys", "/etc/hosts", "/etc/hostname", "/etc/resolv.conf":
		return true
	case adbKeysPath:
		return c.Spec.Android
	}
	for _, b := range c.Spec.Binds {
		if path.Clean("/"+b.Guest) == p {
			return true
		}
	}
	for _, t := range c.Spec.Tmpfs {
		if path.Clean(t.Guest) == p {
			return true
		}
	}
	return false
}
