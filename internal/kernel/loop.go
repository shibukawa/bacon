package kernel

import (
	"encoding/binary"
	"strconv"
	"strings"
	"sync"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// Loop devices: /dev/loop-control and /dev/loop0 to loop7, in privileged
// containers as Docker gives the host's, and more that LOOP_CTL_ADD and
// LOOP_CTL_GET_FREE make (up to loopMax). A loop device reads and writes the
// file it is bound to (losetup), from an offset and up to a size limit, and
// answers the block device ioctls that programs size it with. mount takes a
// read-only ext4 or EROFS on one (blockfs.go): Android's apexd activates its
// APEXes so; Android has their nodes in /dev/block too, as its ueventd
// would make them.

const (
	loopMajor      = 7
	loopCount      = 8   // made at the start
	loopMax        = 256 // made on demand
	loopCtlMinor   = 237 // misc device 10:237
	loopSectorSize = 512
)

// loop ioctls.
const (
	LOOP_SET_FD        = 0x4C00
	LOOP_CLR_FD        = 0x4C01
	LOOP_SET_STATUS    = 0x4C02
	LOOP_GET_STATUS    = 0x4C03
	LOOP_SET_STATUS64  = 0x4C04
	LOOP_GET_STATUS64  = 0x4C05
	LOOP_CHANGE_FD     = 0x4C06
	LOOP_SET_CAPACITY  = 0x4C07
	LOOP_SET_DIRECT_IO = 0x4C08
	LOOP_SET_BLOCK_SZ  = 0x4C09
	LOOP_CONFIGURE     = 0x4C0A
	LOOP_CTL_ADD       = 0x4C80
	LOOP_CTL_REMOVE    = 0x4C81
	LOOP_CTL_GET_FREE  = 0x4C82

	BLKROGET     = 0x125E
	BLKRRPART    = 0x125F
	BLKGETSIZE   = 0x1260
	BLKFLSBUF    = 0x1261
	BLKRASET     = 0x1262 // read-ahead, in sectors
	BLKRAGET     = 0x1263
	BLKSSZGET    = 0x1268
	BLKIOMIN     = 0x1278
	BLKIOOPT     = 0x1279
	BLKPBSZGET   = 0x127B
	BLKDISCARD   = 0x1277
	BLKGETSIZE64 = 0x80081272

	loFlagsReadOnly  = 1
	loFlagsAutoclear = 4

	loopInfo64Size = 232 // struct loop_info64
	loopInfoSize   = 168 // struct loop_info, on 64-bit
)

type loopDev struct {
	mu        sync.Mutex
	file      *File // bound file, nil when free
	offset    int64
	sizeLimit int64 // 0: to the end of the file
	flags     uint32
	name      string // lo_file_name
}

type loopTable struct {
	devs [loopMax]loopDev

	mu     sync.Mutex
	exists [loopMax]bool
	dev    *vfs.Inode // /dev, where the nodes are made
}

// setupLoop makes the device nodes.
func (k *Kernel) setupLoop(dev *vfs.Inode) {
	ctl := vfs.NewInode(dev.FS, S_IFCHR|0o660)
	ctl.Rdev = vfs.Mkdev(10, loopCtlMinor)
	dev.SetChild("loop-control", ctl)
	if k.Android && dev.Child("block") == nil {
		dev.SetChild("block", vfs.NewInode(dev.FS, S_IFDIR|0o755))
	}
	k.loops.dev = dev
	for i := range loopCount {
		k.addLoop(i)
	}
}

// addLoop makes loop device i, if it is not there; it reports whether it
// made it.
func (k *Kernel) addLoop(i int) bool {
	tab := &k.loops
	tab.mu.Lock()
	defer tab.mu.Unlock()
	if tab.exists[i] {
		return false
	}
	tab.exists[i] = true
	for _, dir := range []*vfs.Inode{tab.dev, tab.dev.Child("block")} {
		if dir == nil {
			continue
		}
		n := vfs.NewInode(dir.FS, S_IFBLK|0o660)
		n.Rdev = vfs.Mkdev(loopMajor, uint32(i))
		n.GID = 6 // disk
		dir.SetChild("loop"+itoa(i), n)
	}
	return true
}

// loopExists reports whether loop device i is there.
func (k *Kernel) loopExists(i uint32) bool {
	k.loops.mu.Lock()
	defer k.loops.mu.Unlock()
	return i < loopMax && k.loops.exists[i]
}

// openBlock opens a block device node.
func (t *Thread) openBlock(n *vfs.Inode, flags int) (FileOps, error) {
	major, minor := vfs.DevMajorMinor(n.Rdev)
	if major == loopMajor && t.P.k.Privileged && t.P.k.loopExists(minor) {
		return devFile{&loopFile{d: &t.P.k.loops.devs[minor], minor: int(minor)}, n}, nil
	}
	return nil, ENXIO
}

type loopControl struct {
	fileBase
	k *Kernel
}

func (c loopControl) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	if !t.capable(capSysAdmin) {
		return 0, EPERM
	}
	tab := &c.k.loops
	switch cmd {
	case LOOP_CTL_GET_FREE:
		for i := range tab.devs {
			if !c.k.loopExists(uint32(i)) {
				c.k.addLoop(i)
				return uint64(i), nil
			}
			d := &tab.devs[i]
			d.mu.Lock()
			free := d.file == nil
			d.mu.Unlock()
			if free {
				return uint64(i), nil
			}
		}
		return 0, ENOSPC
	case LOOP_CTL_ADD:
		if int64(arg) < 0 { // the first that is not there
			for i := range loopMax {
				if c.k.addLoop(i) {
					return uint64(i), nil
				}
			}
			return 0, ENOSPC
		}
		if arg >= loopMax {
			return 0, ENOSPC
		}
		if !c.k.addLoop(int(arg)) {
			return 0, EEXIST
		}
		return arg, nil
	case LOOP_CTL_REMOVE:
		if !c.k.loopExists(uint32(arg)) {
			return 0, ENODEV
		}
		d := &tab.devs[arg]
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.file != nil {
			return 0, EBUSY
		}
		return 0, nil
	}
	return 0, EINVAL
}

type loopFile struct {
	fileBase
	d     *loopDev
	minor int
}

// size is the size of the device; d.mu is held.
func (d *loopDev) size() int64 {
	st, err := d.file.Ops.Stat(d.file)
	if err != nil {
		return 0
	}
	n := max(st.Size-d.offset, 0)
	if d.sizeLimit > 0 {
		n = min(n, d.sizeLimit)
	}
	return n &^ (loopSectorSize - 1)
}

func (l *loopFile) Pread(t *Thread, f *File, p []byte, off int64) (int, error) {
	d := l.d
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.file == nil {
		return 0, ENXIO
	}
	if off < 0 {
		return 0, EINVAL
	}
	size := d.size()
	if off >= size {
		return 0, nil
	}
	p = p[:min(int64(len(p)), size-off)]
	return d.file.Ops.Pread(t, d.file, p, d.offset+off)
}

func (l *loopFile) Pwrite(t *Thread, f *File, p []byte, off int64) (int, error) {
	d := l.d
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.file == nil {
		return 0, ENXIO
	}
	if d.flags&loFlagsReadOnly != 0 {
		return 0, EPERM
	}
	if off < 0 {
		return 0, EINVAL
	}
	size := d.size()
	if off >= size && len(p) > 0 {
		return 0, ENOSPC
	}
	p = p[:min(int64(len(p)), size-off)]
	return d.file.Ops.Pwrite(t, d.file, p, d.offset+off)
}

func (l *loopFile) Read(t *Thread, f *File, p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := l.Pread(t, f, p, f.Off)
	f.Off += int64(n)
	return n, err
}

func (l *loopFile) Write(t *Thread, f *File, p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := l.Pwrite(t, f, p, f.Off)
	f.Off += int64(n)
	return n, err
}

func (l *loopFile) Seek(f *File, off int64, whence int) (int64, error) {
	l.d.mu.Lock()
	var size int64
	if l.d.file != nil {
		size = l.d.size()
	}
	l.d.mu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	switch whence {
	case 0: // SEEK_SET
	case 1: // SEEK_CUR
		off += f.Off
	case 2: // SEEK_END
		off += size
	default:
		return 0, EINVAL
	}
	if off < 0 {
		return 0, EINVAL
	}
	f.Off = off
	return off, nil
}

func (l *loopFile) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	d := l.d
	le := binary.LittleEndian
	put := func(b []byte) (uint64, error) { return 0, t.P.MM.CopyOut(arg, b) }
	switch cmd {
	case LOOP_SET_FD, LOOP_CONFIGURE:
		if !t.capable(capSysAdmin) {
			return 0, EPERM
		}
		fd := int(int32(arg))
		var info []byte
		if cmd == LOOP_CONFIGURE { // struct loop_config: fd, block_size, loop_info64, reserved
			b := make([]byte, 8+loopInfo64Size+64)
			if err := t.P.MM.CopyIn(arg, b); err != nil {
				return 0, EFAULT
			}
			fd, info = int(int32(le.Uint32(b))), b[8:8+loopInfo64Size]
		}
		bf, err := t.getIOFile(fd)
		if err != nil {
			return 0, err
		}
		if st, _ := bf.Ops.Stat(bf); st.Mode&S_IFMT != S_IFREG && st.Mode&S_IFMT != S_IFBLK {
			bf.DecRef()
			return 0, EINVAL
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.file != nil {
			bf.DecRef()
			return 0, EBUSY
		}
		d.file, d.offset, d.sizeLimit, d.flags, d.name = bf, 0, 0, 0, bf.Path
		if !bf.Writable() {
			d.flags |= loFlagsReadOnly
		}
		if info != nil {
			d.setStatus64(info)
		}
		return 0, nil
	case LOOP_CHANGE_FD:
		return 0, EINVAL // only for read-only devices; not kept
	case LOOP_CLR_FD:
		d.mu.Lock()
		bf := d.file
		d.file = nil
		d.mu.Unlock()
		if bf == nil {
			return 0, ENXIO
		}
		bf.DecRef()
		return 0, nil
	case LOOP_SET_STATUS, LOOP_SET_STATUS64:
		n := loopInfoSize
		if cmd == LOOP_SET_STATUS64 {
			n = loopInfo64Size
		}
		b := make([]byte, n)
		if err := t.P.MM.CopyIn(arg, b); err != nil {
			return 0, EFAULT
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.file == nil {
			return 0, ENXIO
		}
		if cmd == LOOP_SET_STATUS64 {
			d.setStatus64(b)
		} else {
			d.offset = int64(int32(le.Uint32(b[32:])))
			d.setFlags(le.Uint32(b[44:]))
			d.name = cstring(b[48:112])
		}
		return 0, nil
	case LOOP_GET_STATUS, LOOP_GET_STATUS64:
		d.mu.Lock()
		if d.file == nil {
			d.mu.Unlock()
			return 0, ENXIO
		}
		st, _ := d.file.Ops.Stat(d.file)
		var b []byte
		if cmd == LOOP_GET_STATUS64 {
			b = make([]byte, loopInfo64Size)
			le.PutUint64(b[0:], st.Dev)
			le.PutUint64(b[8:], st.Ino)
			le.PutUint64(b[24:], uint64(d.offset))
			le.PutUint64(b[32:], uint64(d.sizeLimit))
			le.PutUint32(b[40:], uint32(l.minor))
			le.PutUint32(b[52:], d.flags)
			copy(b[56:56+63], d.name)
		} else {
			b = make([]byte, loopInfoSize)
			le.PutUint32(b[0:], uint32(l.minor))
			le.PutUint64(b[8:], st.Dev)
			le.PutUint64(b[16:], st.Ino)
			le.PutUint32(b[32:], uint32(d.offset))
			le.PutUint32(b[44:], d.flags)
			copy(b[48:48+63], d.name)
		}
		d.mu.Unlock()
		return put(b)
	case BLKRASET: // apexd sets it; reads are not ahead here
		return 0, nil
	case BLKRAGET:
		return put(le.AppendUint64(nil, 256))
	case LOOP_SET_CAPACITY, LOOP_SET_DIRECT_IO, LOOP_SET_BLOCK_SZ, BLKFLSBUF, BLKDISCARD:
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.file == nil {
			return 0, ENXIO
		}
		return 0, nil
	case BLKGETSIZE64, BLKGETSIZE:
		d.mu.Lock()
		var size int64
		if d.file != nil {
			size = d.size()
		}
		d.mu.Unlock()
		if cmd == BLKGETSIZE {
			size /= loopSectorSize
		}
		return put(le.AppendUint64(nil, uint64(size)))
	case BLKSSZGET, BLKPBSZGET, BLKIOMIN:
		return put(le.AppendUint32(nil, loopSectorSize))
	case BLKIOOPT:
		return put(le.AppendUint32(nil, 0))
	case BLKROGET:
		d.mu.Lock()
		ro := uint32(d.flags & loFlagsReadOnly)
		d.mu.Unlock()
		return put(le.AppendUint32(nil, ro))
	case BLKRRPART:
		return 0, EINVAL // no partitions
	}
	return 0, ENOTTY
}

// setStatus64 takes struct loop_info64; d.mu is held.
func (d *loopDev) setStatus64(b []byte) {
	le := binary.LittleEndian
	d.offset = int64(le.Uint64(b[24:]))
	d.sizeLimit = int64(le.Uint64(b[32:]))
	d.setFlags(le.Uint32(b[52:]))
	if name := cstring(b[56:120]); name != "" {
		d.name = name
	}
}

// setFlags takes the flags that can be changed (LO_FLAGS_AUTOCLEAR and
// others); read-only stays as the file was opened.
func (d *loopDev) setFlags(v uint32) {
	d.flags = d.flags&loFlagsReadOnly | v&^loFlagsReadOnly
}

// setupLoopSys makes /sys/block/loopN, where losetup and lsblk find what a
// device is bound to.
func (k *Kernel) setupLoopSys(sys *vfs.Inode) {
	block := vfs.NewInode(sys.FS, S_IFDIR|0o755)
	sys.SetChild("block", block)
	devBlock := vfs.NewInode(sys.FS, S_IFDIR|0o755) // /sys/dev/block/7:N, how util-linux finds a device
	devDir := sys.Child("dev")
	if devDir == nil {
		devDir = vfs.NewInode(sys.FS, S_IFDIR|0o755)
		sys.SetChild("dev", devDir)
	}
	devDir.SetChild("block", devBlock)
	devBlock.GenChild = func(name string) *vfs.Inode {
		n, err := strconv.Atoi(strings.TrimPrefix(name, "7:"))
		if !strings.HasPrefix(name, "7:") || err != nil || n < 0 || !k.loopExists(uint32(n)) {
			return nil
		}
		return symNode(func() string { return "../../block/loop" + itoa(n) })
	}
	block.GenChild = func(name string) *vfs.Inode {
		n, err := strconv.Atoi(strings.TrimPrefix(name, "loop"))
		if !strings.HasPrefix(name, "loop") || err != nil || n < 0 || !k.loopExists(uint32(n)) {
			return nil
		}
		return k.loopSysDir(n)
	}
	for i := range loopCount { // listed; those made later are found by name
		devBlock.SetChild("7:"+itoa(i), symNode(func() string { return "../../block/loop" + itoa(i) }))
		block.SetChild("loop"+itoa(i), k.loopSysDir(i))
	}
}

// loopSysDir is /sys/block/loopN.
func (k *Kernel) loopSysDir(i int) *vfs.Inode {
	{
		d := &k.loops.devs[i]
		get := func(f func() string) *vfs.Inode {
			return genText(func() string {
				d.mu.Lock()
				defer d.mu.Unlock()
				return f() + "\n"
			})
		}
		return dirNode(func() map[string]*vfs.Inode {
			m := map[string]*vfs.Inode{
				"dev": genText(func() string { return "7:" + itoa(i) + "\n" }),
				"size": get(func() string {
					if d.file == nil {
						return "0"
					}
					return strconv.FormatInt(d.size()/loopSectorSize, 10)
				}),
				"ro":        get(func() string { return itoa(int(d.flags & loFlagsReadOnly)) }),
				"removable": genText(func() string { return "0\n" }),
				// apexd tunes these; writes change nothing.
				"queue": dirNode(func() map[string]*vfs.Inode {
					m := map[string]*vfs.Inode{
						"read_ahead_kb": genText(func() string { return "128\n" }),
						"nr_requests":   genText(func() string { return "128\n" }),
						"scheduler":     genText(func() string { return "[none]\n" }),
					}
					for _, n := range m {
						n.Mode = S_IFREG | 0o644
					}
					return m
				}),
			}
			d.mu.Lock()
			bound := d.file != nil
			d.mu.Unlock()
			if bound { // as Linux: loop/ only while the device is bound
				m["loop"] = dirNode(func() map[string]*vfs.Inode {
					return map[string]*vfs.Inode{
						"backing_file": get(func() string { return d.name }),
						"offset":       get(func() string { return strconv.FormatInt(d.offset, 10) }),
						"sizelimit":    get(func() string { return strconv.FormatInt(d.sizeLimit, 10) }),
						"autoclear":    get(func() string { return itoa(int(d.flags & loFlagsAutoclear >> 2)) }),
						"partscan":     genText(func() string { return "0\n" }),
						"dio":          genText(func() string { return "0\n" }),
					}
				})
			}
			return m
		})
	}
}
