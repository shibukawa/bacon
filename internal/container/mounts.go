package container

import (
	"archive/tar"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/vfs"
)

// Tmpfs is an empty file system in memory (docker run --tmpfs). Its contents
// end with the run of the container.
type Tmpfs struct {
	Guest    string
	Mode     uint32
	UID, GID uint32
	ReadOnly bool
	Options  string // as shown in /proc/mounts
	Size     int64  // size=, in bytes: writes beyond it fail with ENOSPC; 0: none
}

// ParseTmpfs reads the options of docker run --tmpfs
// ("rw,size=64m,mode=1770"). The files may hold at most size bytes, as on
// Linux; what they hold is memory of the host.
func ParseTmpfs(guest, opts string) (Tmpfs, error) {
	t := Tmpfs{Guest: guest, Mode: 0o1777}
	if !path.IsAbs(guest) {
		return t, fmt.Errorf("invalid mount path %q: it must be absolute", guest)
	}
	shown := []string{"rw"}
	for _, o := range strings.Split(opts, ",") {
		k, v, hasValue := strings.Cut(strings.TrimSpace(o), "=")
		number := func(base int) (uint32, error) {
			n, err := strconv.ParseUint(v, base, 32)
			if err != nil {
				return 0, fmt.Errorf("invalid tmpfs option %q", o)
			}
			return uint32(n), nil
		}
		var err error
		switch k {
		case "":
			continue
		case "ro":
			t.ReadOnly, shown[0] = true, "ro"
			continue
		case "rw":
			t.ReadOnly, shown[0] = false, "rw"
			continue
		case "mode":
			t.Mode, err = number(8)
		case "uid":
			t.UID, err = number(10)
		case "gid":
			t.GID, err = number(10)
		case "size":
			if t.Size, err = tmpfsSize(v); err != nil || !hasValue {
				err = fmt.Errorf("invalid tmpfs option %q", o)
			}
		case "nr_blocks", "nr_inodes", "mpol", "huge":
			if !hasValue {
				err = fmt.Errorf("invalid tmpfs option %q", o)
			}
		case "exec", "noexec", "suid", "nosuid", "dev", "nodev", "sync", "async", "dirsync", "remount",
			"atime", "noatime", "diratime", "nodiratime", "relatime", "norelatime", "strictatime", "nostrictatime",
			"mand", "nomand", "bind", "rbind", "private", "rprivate", "shared", "rshared", "slave", "rslave", "unbindable", "runbindable":
		default:
			err = fmt.Errorf("invalid tmpfs option %q", o)
		}
		if err != nil {
			return t, err
		}
		shown = append(shown, o)
	}
	t.Options = strings.Join(shown, ",")
	return t, nil
}

// tmpfsSize reads a size of tmpfs: bytes, or with k, m or g (powers of 1024).
// A percentage of the memory is taken as no limit.
func tmpfsSize(v string) (int64, error) {
	if strings.HasSuffix(v, "%") {
		_, err := strconv.ParseUint(strings.TrimSuffix(v, "%"), 10, 32)
		return 0, err
	}
	mul := int64(1)
	if v != "" {
		switch v[len(v)-1] {
		case 'k', 'K':
			mul = 1 << 10
		case 'm', 'M':
			mul = 1 << 20
		case 'g', 'G':
			mul = 1 << 30
		}
		if mul != 1 {
			v = v[:len(v)-1]
		}
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 || n > (1<<62)/mul {
		return 0, fmt.Errorf("invalid size %q", v)
	}
	return n * mul, nil
}

func (c *Container) mountTmpfs(t Tmpfs) error {
	mp, err := c.MkdirAll(t.Guest)
	if err != nil {
		return fmt.Errorf("tmpfs %s: %w", t.Guest, err)
	}
	fs := vfs.NewFS("")
	fs.Limit = t.Size
	root := vfs.NewDir(fs, t.Mode&0o7777)
	fs.Root = root
	root.UID, root.GID = t.UID, t.GID
	root.FS.ReadOnly = t.ReadOnly
	vfs.Mount(mp, root)
	c.mountpoints = append(c.mountpoints, mp)
	return nil
}

// copyUp gives the new volume src the files that the image has at mp, where
// it is about to be mounted, and the mode and owner of that directory.
func (c *Container) copyUp(mp, src *vfs.Inode) error {
	pr, pw := io.Pipe()
	go func() {
		tw := tar.NewWriter(pw)
		err := vfs.Export(tw, mp, ".")
		if err == nil {
			err = tw.Close()
		}
		pw.CloseWithError(err)
	}()
	err := vfs.Import(vfs.Walker{Root: c.Root}, src, pr, vfs.ImportOptions{})
	pr.CloseWithError(err) // ends the goroutine after an error
	return err
}

// emptyDir reports whether dir has no files.
func emptyDir(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer f.Close()
	_, err = f.Readdirnames(1)
	return err == io.EOF
}

// NeedsCopyUp reports whether mounting b copies files into it.
func (b Bind) NeedsCopyUp() bool { return b.Populate && emptyDir(b.Host) }

// mountInfos is what /proc/mounts says about the mounts of the spec.
func (s *Spec) mountInfos() []kernel.MountInfo {
	var out []kernel.MountInfo
	for _, b := range mountOrder(s.Binds) {
		o := "rw,relatime"
		if b.ReadOnly {
			o = "ro,relatime"
		}
		out = append(out, kernel.MountInfo{Source: "bacon", Target: path.Clean(b.Guest), Type: "ext4", Options: o})
	}
	for _, t := range s.Tmpfs {
		out = append(out, kernel.MountInfo{Source: "tmpfs", Target: path.Clean(t.Guest), Type: "tmpfs", Options: t.Options})
	}
	return out
}

// hostConf is what programs see of the spec's settings.
func (s *Spec) hostConf() kernel.HostConf {
	return kernel.HostConf{ShmSize: s.ShmSize, ReadOnlyRoot: s.ReadOnlyRoot, Sysctls: s.Sysctls, Mounts: s.mountInfos()}
}

// setReadOnly makes the root file system as the spec wants it.
func (c *Container) setReadOnly(on bool) {
	if c.Root != nil && c.Root.FS != nil {
		c.Root.FS.ReadOnly = on
	}
}
