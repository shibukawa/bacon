package kernel

import (
	"encoding/binary"
	"fmt"
	"os"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// The ioctls of sync files (gpuFence), as drivers/dma-buf/sync_file.c has
// them. Android asks every fence it gets for its state and the time it
// signaled (sync_file_info, for frame timing), and merges the fences of
// layers into one (sync_merge).

const (
	syncIocMerge    = 0xc0303e03 // _IOWR('>', 3, struct sync_merge_data)
	syncIocFileInfo = 0xc0383e04 // _IOWR('>', 4, struct sync_file_info)

	syncMergeDataSize = 48 // name[32], fd2, fence, flags, pad
	syncFileInfoSize  = 56 // name[32], status, flags, num_fences, pad, sync_fence_info
	syncFenceInfoSize = 80 // obj_name[32], driver_name[32], status, flags, timestamp_ns
)

// fenceKind says whose a fence is: the names SYNC_IOC_FILE_INFO gives.
type fenceKind uint8

const (
	fenceGPU fenceKind = iota // EXECBUFFER of the render node
	fenceKMS                  // OUT_FENCE_PTR of an atomic commit
)

var le = binary.LittleEndian

func (k fenceKind) names() (timeline, driver string) {
	if k == fenceKMS {
		return "CRTC:1-crtc-0", "virtio_gpu"
	}
	return "virtio_gpu", "virtio_gpu"
}

func (f *gpuFence) Ioctl(t *Thread, _ *File, cmd, arg uint64) (uint64, error) {
	switch cmd {
	case syncIocMerge:
		return 0, f.merge(t, arg)
	case syncIocFileInfo:
		return 0, f.fileInfo(t, arg)
	}
	return 0, ENOTTY
}

// wait blocks until the fence signals.
func (f *gpuFence) wait() {
	if f.signaled.Load() {
		return
	}
	ch := make(chan struct{}, 1)
	f.q.Subscribe(ch)
	defer f.q.Unsubscribe(ch)
	for !f.signaled.Load() {
		select {
		case <-ch:
		case <-time.After(time.Second):
		}
	}
}

// fences returns the fences that f stands for: itself, or those it merged.
func (f *gpuFence) fences() []*gpuFence {
	if f.parts != nil {
		return f.parts
	}
	return []*gpuFence{f}
}

// mergeFences returns a fence that signals once a and b have, which keeps
// each of their fences once, as dma_fence_array does.
func mergeFences(k *Kernel, a, b *gpuFence) *gpuFence {
	var parts []*gpuFence
	seen := map[*gpuFence]bool{}
	for _, p := range append(a.fences(), b.fences()...) {
		if !seen[p] {
			seen[p] = true
			parts = append(parts, p)
		}
	}
	m := &gpuFence{parts: parts}
	done := func() {
		var at int64
		for _, p := range parts {
			at = max(at, p.at.Load())
		}
		if at == 0 && k != nil {
			at = int64(k.monoNow())
		}
		m.at.Store(at)
		m.signal()
	}
	for _, p := range parts {
		if !p.signaled.Load() {
			go func() {
				for _, p := range parts {
					p.wait()
				}
				done()
			}()
			return m
		}
	}
	done()
	return m
}

// merge is SYNC_IOC_MERGE: a new sync file of f and the one of fd2.
func (f *gpuFence) merge(t *Thread, arg uint64) error {
	var b [syncMergeDataSize]byte
	if err := t.P.MM.CopyIn(arg, b[:]); err != nil {
		return EFAULT
	}
	if le.Uint32(b[40:]) != 0 || le.Uint32(b[44:]) != 0 { // flags, pad
		return EINVAL
	}
	other, err := t.FDs().Get(int(int32(le.Uint32(b[32:]))))
	if err != nil {
		return EBADF
	}
	defer other.DecRef()
	g, ok := other.Ops.(*gpuFence)
	if !ok {
		return EINVAL
	}
	m := mergeFences(t.P.k, f, g)
	if gpuDebug {
		fmt.Fprintf(os.Stderr, "sync_file: %s merges fences %d (signaled %v) and %d (signaled %v)\n", t.comm(), f.id, f.signaled.Load(), g.id, g.signaled.Load())
	}
	copy(m.name[:], b[:32])
	m.name[31] = 0
	fd, err := t.FDs().Install(NewFile(m, nil, O_RDWR, "anon_inode:sync_file"), 0, true, t.P.fdLimit())
	if err != nil {
		return err
	}
	le.PutUint32(b[36:], uint32(fd))
	if err := t.P.MM.CopyOut(arg, b[:]); err != nil {
		return EFAULT
	}
	return nil
}

// fileInfo is SYNC_IOC_FILE_INFO. With num_fences 0 it tells how many
// fences there are; given room for them, it describes each too.
func (f *gpuFence) fileInfo(t *Thread, arg uint64) error {
	var b [syncFileInfoSize]byte
	if err := t.P.MM.CopyIn(arg, b[:]); err != nil {
		return EFAULT
	}
	entries, err := f.info(b[:])
	if err != nil {
		return err
	}
	if entries != nil {
		if err := t.P.MM.CopyOut(le.Uint64(b[48:]), entries); err != nil {
			return EFAULT
		}
	}
	if err := t.P.MM.CopyOut(arg, b[:]); err != nil {
		return EFAULT
	}
	return nil
}

// info fills in the struct sync_file_info in b, and returns the struct
// sync_fence_info of each fence if b leaves room for them (else nil).
func (f *gpuFence) info(b []byte) ([]byte, error) {
	if le.Uint32(b[36:]) != 0 || le.Uint32(b[44:]) != 0 { // flags, pad
		return nil, EINVAL
	}
	fences := f.fences()
	var out []byte
	if room := le.Uint32(b[40:]); room != 0 {
		if room < uint32(len(fences)) {
			return nil, EINVAL
		}
		out = make([]byte, len(fences)*syncFenceInfoSize)
		for i, p := range fences {
			e := out[i*syncFenceInfoSize:]
			timeline, driver := p.kind.names()
			copy(e[0:31], timeline)
			copy(e[32:63], driver)
			if p.signaled.Load() {
				le.PutUint32(e[64:], 1)
				le.PutUint64(e[72:], uint64(p.at.Load()))
			}
		}
	}
	clear(b[:32])
	copy(b[:31], f.name[:])
	var status uint32
	if f.signaled.Load() {
		status = 1
	}
	le.PutUint32(b[32:], status)
	le.PutUint32(b[40:], uint32(len(fences)))
	return out, nil
}
