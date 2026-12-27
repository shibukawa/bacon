package kernel

import (
	"fmt"
	"sync"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// Namespaces as /proc/PID/ns has them: links that read mnt:[N] and open as
// the namespace (nsfs), for setns. All processes of a container share one of
// each but the mount namespaces that Android's processes make
// (unshare(CLONE_NEWNS)). Android 16 and later's init opens its own
// (/proc/self/ns/mnt) to start services in it, and stopped without.

// nsTypes are the namespaces, with their CLONE_NEW flags.
var nsTypes = []struct {
	name string
	flag uint64
}{
	{"ipc", 0x08000000}, {"mnt", 0x00020000}, {"net", 0x40000000}, {"pid", 0x20000000}, {"uts", 0x04000000},
}

const nsFirstIno = 4026532000

type nsFiles struct {
	mu    sync.Mutex
	other map[string]*vfs.Inode      // all but mnt
	mnt   map[*vfs.Mounts]*vfs.Inode // nil: the one of all
	boot  *vfs.Mounts                // init's bootstrap namespace, which stands for the one of all once init made it
	def   *vfs.Mounts                // init's default namespace
	next  uint64
}

// nsInode is the namespace name of p.
func (k *Kernel) nsInode(p *Process, name string) *vfs.Inode {
	s := &k.ns
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.other == nil {
		s.other, s.mnt, s.next = map[string]*vfs.Inode{}, map[*vfs.Mounts]*vfs.Inode{}, nsFirstIno+uint64(len(nsTypes))
		for i, t := range nsTypes {
			n := vfs.NewInode(procFS, S_IFREG|0o444)
			n.Gen = func() []byte { return nil } // opens, reads nothing
			n.Ino = nsFirstIno + uint64(i)
			s.other[t.name] = n
		}
	}
	if name != "mnt" {
		return s.other[name]
	}
	ms := p.mounts.Load()
	if ms == nil || ms == s.boot {
		return s.other["mnt"]
	}
	n := s.mnt[ms]
	if n == nil {
		n = vfs.NewInode(procFS, S_IFREG|0o444)
		n.Gen = func() []byte { return nil }
		n.Ino = s.next
		s.next++
		s.mnt[ms] = n
	}
	return n
}

// nsLink is /proc/PID/ns/name of p.
func (k *Kernel) nsLink(p *Process, name string) *vfs.Inode {
	l := symNode(func() string { return fmt.Sprintf("%s:[%d]", name, k.nsInode(p, name).Ino) })
	l.Magic = func() *vfs.Inode { return k.nsInode(p, name) }
	return l
}

// setns joins the namespace of fd: the mount namespace that it is of, or the
// one of all; the others are the ones there are.
func (t *Thread) setns(fd int, nstype uint64) uint64 {
	f, err := t.getFile(fd)
	if err != nil {
		return errno(EBADF)
	}
	k := t.P.k
	k.ns.mu.Lock()
	defer k.ns.mu.Unlock()
	for _, typ := range nsTypes {
		if n := k.ns.other[typ.name]; n != nil && f.Inode == n {
			if nstype != 0 && nstype != typ.flag {
				return errno(EINVAL)
			}
			if typ.name == "mnt" {
				if !t.capable(capSysAdmin) {
					return errno(EPERM)
				}
				t.P.mounts.Store(k.ns.boot) // nil until init made it
			}
			return 0
		}
	}
	for ms, n := range k.ns.mnt {
		if f.Inode == n {
			if nstype != 0 && nstype != 0x00020000 {
				return errno(EINVAL)
			}
			if !t.capable(capSysAdmin) {
				return errno(EPERM)
			}
			t.P.mounts.Store(ms)
			return 0
		}
	}
	return errno(EINVAL)
}
