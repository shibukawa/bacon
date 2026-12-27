package vfs

import "sync"

// Mounts are the mounts of a mount namespace of its own (unshare
// CLONE_NEWNS), over those that all see: what is mounted on a mount point
// here is seen instead of what is mounted there for all, and a mount of all
// that is unmounted here is not seen here.
type Mounts struct {
	mu sync.RWMutex
	m  map[*Inode]*Inode // mount point -> what is mounted; nil: unmounted here

	// Shared is set for a namespace whose mounts are all's but under the
	// directories that its maker made private (the kernel decides which):
	// as with Linux's shared propagation, in the namespaces of Android's
	// init.
	Shared bool
}

func NewMounts() *Mounts { return &Mounts{m: map[*Inode]*Inode{}} }

// Fork is a copy: a namespace made from this one.
func (ms *Mounts) Fork() *Mounts {
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	n := NewMounts()
	for k, v := range ms.m {
		n.m[k] = v
	}
	return n
}

// Mount attaches root at mountpoint here, as Mount does for all.
func (ms *Mounts) Mount(mountpoint, root *Inode) {
	root.Parent = mountpoint.Parent
	ms.Bind(mountpoint, root)
}

// Bind makes dir visible at mountpoint here, as Bind does for all.
func (ms *Mounts) Bind(mountpoint, dir *Inode) {
	ms.mu.Lock()
	ms.m[mountpoint] = dir
	ms.mu.Unlock()
	treeGen.Add(1)
}

// Unmount detaches what is mounted at the mount point that root is mounted
// on here; one of all is hidden here. It reports whether root was mounted.
func (ms *Mounts) Unmount(root *Inode, global func(root *Inode) *Inode) bool {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	for mp, r := range ms.m {
		if r == root {
			delete(ms.m, mp)
			treeGen.Add(1)
			return true
		}
	}
	if mp := global(root); mp != nil {
		ms.m[mp] = nil
		treeGen.Add(1)
		return true
	}
	return false
}

func (ms *Mounts) cross(n *Inode) *Inode {
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	for range maxSymlinks * 100 { // mounts cannot loop; a bound
		if r, ok := ms.m[n]; ok {
			if r == nil {
				return n
			}
			n = r
			continue
		}
		n.mu.Lock()
		next := n.Mounted
		n.mu.Unlock()
		if next == nil {
			return n
		}
		n = next
	}
	return n
}
