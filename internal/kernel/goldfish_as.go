package kernel

// /dev/goldfish_address_space, the Android Emulator's "address space"
// device, for Android: its Codec2 decoders (libcodec2_goldfish_*dec.so)
// decode on the host through it. A client opens the device, allocates a
// block (ALLOCATE_BLOCK), maps it at the offset the driver returned, and
// pings: the first ping of an open file names its sub-device (Media), the
// later ones hand an operation to it. A ping returns once the host has
// handled the operation, as in the emulator.
//
// A block is plain memory, which both the guest (through its mapping) and
// the kernel (goldfish_media.go) read and write. Only the Media sub-device
// is there; the shared host memory of the other sub-devices (CLAIM_SHARED)
// is not.

import (
	"fmt"
	"os"
	"sync"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vfs"
)

const (
	goldfishASMinor = 58 // misc, below ashmem's

	// _IOWR('G', nr, T) of the driver's uapi (goldfish_address_space.h).
	gfasAllocateBlock   = 0xc018470a // struct goldfish_address_space_allocate_block {size, offset, phys_addr u64}
	gfasDeallocateBlock = 0xc008470b // __u64 offset
	gfasPing            = 0xc028470c // struct goldfish_address_space_ping
	gfasClaimShared     = 0xc010470d // struct goldfish_address_space_claim_shared {offset, size u64}
	gfasUnclaimShared   = 0xc008470e // __u64 offset

	gfasPingSize = 40 // offset, size, metadata u64; version, wait_fd, wait_flags, direction u32

	// Sub-devices (GoldfishAddressSpaceSubdeviceType).
	gfasNoSubdevice = -1
	gfasMedia       = 1

	gfasMaxBlock  = 64 << 20 // the media transport takes 4 KiB + 32 MiB
	gfasMaxBlocks = 16
	// gfasPhysBase is where the blocks are said to be in the guest's
	// physical memory (phys_addr); nothing uses it but to print it.
	gfasPhysBase = 0x2_0000_0000
)

func (k *Kernel) setupGoldfishAS(dev *vfs.Inode) {
	n := vfs.NewInode(dev.FS, S_IFCHR|0o666)
	n.Rdev = vfs.Mkdev(10, goldfishASMinor)
	dev.SetChild("goldfish_address_space", n)
}

// gfasBlock is an allocated block: its offset is that of the mapping.
type gfasBlock struct {
	off, size uint64
	obj       *mm.SharedObject
	refs      int // the allocation and the pings at work on it; guarded by gfasFile.mu
}

// gfasFile is an open of the device: its blocks and its sub-device.
type gfasFile struct {
	fileBase
	k      *Kernel
	mu     sync.Mutex
	blocks map[uint64]*gfasBlock // by offset
	next   uint64                // offset of the next block
	subdev int64
	media  *gfMedia
}

func (k *Kernel) openGoldfishAS() FileOps {
	return &gfasFile{k: k, blocks: map[uint64]*gfasBlock{}, subdev: gfasNoSubdevice}
}

func (g *gfasFile) Stat(*File) (Stat, error) {
	return Stat{Mode: S_IFCHR | 0o666, Rdev: vfs.Mkdev(10, goldfishASMinor), Nlink: 1, Blksize: 4096}, nil
}

func (g *gfasFile) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	as := t.P.MM
	switch cmd {
	case gfasAllocateBlock:
		var b [24]byte
		if as.CopyIn(arg, b[:]) != nil {
			return 0, EFAULT
		}
		size := (ble.Uint64(b[0:]) + mm.PageSize - 1) &^ (mm.PageSize - 1)
		if size == 0 || size > gfasMaxBlock {
			return 0, EINVAL
		}
		g.mu.Lock()
		if len(g.blocks) >= gfasMaxBlocks {
			g.mu.Unlock()
			return 0, ENOMEM
		}
		blk := &gfasBlock{off: g.next, size: size, obj: mm.NewSharedObject(g.k.M.Mem, nil), refs: 1}
		g.next += size
		g.blocks[blk.off] = blk
		g.mu.Unlock()
		ble.PutUint64(b[0:], size)
		ble.PutUint64(b[8:], blk.off)
		ble.PutUint64(b[16:], gfasPhysBase+blk.off)
		if as.CopyOut(arg, b[:]) != nil {
			g.free(blk.off)
			return 0, EFAULT
		}
		return 0, nil

	case gfasDeallocateBlock:
		var b [8]byte
		if as.CopyIn(arg, b[:]) != nil {
			return 0, EFAULT
		}
		if !g.free(ble.Uint64(b[:])) {
			return 0, ENXIO
		}
		return 0, nil

	case gfasPing:
		var b [gfasPingSize]byte
		if as.CopyIn(arg, b[:]) != nil {
			return 0, EFAULT
		}
		if err := g.ping(b[:]); err != nil {
			return 0, err
		}
		if as.CopyOut(arg, b[:]) != nil {
			return 0, EFAULT
		}
		return 0, nil

	case gfasClaimShared, gfasUnclaimShared:
		// Shared host memory comes from the host memory allocators,
		// which are not here.
		return 0, EINVAL
	}
	return 0, ENOTTY
}

// ping hands a ping to the sub-device, or names it with the first one
// (metadata is the type; it stays in the reply, which the guest library
// takes as success).
func (g *gfasFile) ping(b []byte) error {
	offset, metadata := ble.Uint64(b[0:]), ble.Uint64(b[16:])
	g.mu.Lock()
	if g.subdev == gfasNoSubdevice {
		defer g.mu.Unlock()
		switch int64(metadata) {
		case gfasMedia:
			g.subdev = gfasMedia
			g.media = newGfMedia(g.k.gfMediaLog, g.k.gfMediaRender())
			return nil
		}
		g.k.Unsupported(fmt.Sprintf("goldfish_address_space: sub-device %d", int64(metadata)))
		return ENODEV
	}
	blk, media := g.blocks[offset], g.media
	if blk != nil {
		blk.refs++ // the block may be freed while the host works on it
	}
	g.mu.Unlock()
	if blk == nil {
		return EINVAL
	}
	media.handle(blk.obj, blk.size, metadata)
	g.mu.Lock()
	g.putLocked(blk)
	g.mu.Unlock()
	return nil
}

func (g *gfasFile) putLocked(blk *gfasBlock) {
	if blk.refs--; blk.refs == 0 {
		blk.obj.Release() // the guest's mappings keep it
	}
}

func (g *gfasFile) free(off uint64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	blk := g.blocks[off]
	if blk == nil {
		return false
	}
	delete(g.blocks, off)
	g.putLocked(blk)
	return true
}

// Mmap maps (a part of) one block.
func (g *gfasFile) Mmap(off, length uint64) (*mm.SharedObject, uint64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, blk := range g.blocks {
		if off >= blk.off && off-blk.off < blk.size {
			if off-blk.off+length > blk.size {
				return nil, 0, EINVAL
			}
			return blk.obj, off - blk.off, nil
		}
	}
	return nil, 0, EINVAL
}

func (g *gfasFile) Release() {
	g.mu.Lock()
	for _, blk := range g.blocks {
		g.putLocked(blk)
	}
	media := g.media
	g.blocks, g.media = nil, nil
	g.mu.Unlock()
	if media != nil {
		media.close()
	}
}

// gfMediaLog tells what goes wrong with the host's codecs.
func (k *Kernel) gfMediaLog(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "bacon: goldfish media: "+format+"\n", args...)
}
