package kernel

// bpf(2) for Android, without running programs. Android's bpfloader loads
// the eBPF objects of the system at boot and stops the boot if it cannot;
// netd and the connectivity stack then use their maps. Here maps are real
// (hash, array, per CPU, LPM trie, ring buffer), held in the kernel and
// pinned in bpffs; programs and BTF are taken and kept, but never run:
// attaching one is noted (for BPF_PROG_QUERY) and does nothing. So what the
// programs would fill in (traffic counts, say) stays empty.

import (
	"bytes"
	"encoding/binary"
	"runtime"
	"sort"
	"sync"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vfs"
)

const (
	bpfMapCreate          = 0
	bpfMapLookupElem      = 1
	bpfMapUpdateElem      = 2
	bpfMapDeleteElem      = 3
	bpfMapGetNextKey      = 4
	bpfProgLoad           = 5
	bpfObjPin             = 6
	bpfObjGet             = 7
	bpfProgAttach         = 8
	bpfProgDetach         = 9
	bpfProgGetNextID      = 11
	bpfMapGetNextID       = 12
	bpfProgGetFdByID      = 13
	bpfMapGetFdByID       = 14
	bpfObjGetInfoByFd     = 15
	bpfProgQuery          = 16
	bpfRawTracepointOpen  = 17
	bpfBtfLoad            = 18
	bpfBtfGetFdByID       = 19
	bpfMapLookupAndDelete = 21
	bpfMapFreeze          = 22
	bpfBtfGetNextID       = 23
	bpfLinkCreate         = 28

	bpfFsMagic = 0xcafe4a11

	bpfRdonlyProg = 1 << 7

	bpfAny     = 0
	bpfNoExist = 1
	bpfExist   = 2
)

// Map types (enum bpf_map_type) that bacon tells apart.
const (
	bpfMapHash          = 1
	bpfMapArray         = 2
	bpfMapProgArray     = 3
	bpfMapPerfEvent     = 4
	bpfMapPercpuHash    = 5
	bpfMapPercpuArray   = 6
	bpfMapCgroupArray   = 8
	bpfMapLruPercpuHash = 10
	bpfMapLpmTrie       = 11
	bpfMapArrayOfMaps   = 12
	bpfMapDevmap        = 14
	bpfMapDevmapHash    = 25
	bpfMapCpumap        = 16
	bpfMapXskmap        = 17
	bpfMapRingbuf       = 27

	// Local storage: a value per socket, inode, task or cgroup, keyed by
	// its descriptor; made with max_entries 0 (Android 17's netd.o has
	// sk_storage).
	bpfMapSkStorage    = 24
	bpfMapInodeStorage = 28
	bpfMapTaskStorage  = 29
	bpfMapCgrpStorage  = 32
)

// bpfState is the kernel's: objects by id, and what is attached where.
type bpfState struct {
	mu       sync.Mutex
	nextID   uint32
	maps     map[uint32]*bpfMap
	progs    map[uint32]*bpfProg
	btfs     map[uint32]*bpfBtf
	attached map[bpfAttach][]uint32 // prog ids
	fss      map[*vfs.FS]bool       // bpffs mounts
	// anon is the inode of every bpf fd, as Linux's anon_inode, which they
	// share: what locks are on. netd locks maps by their IDs as ranges of
	// it (bpfLock), and checks at start that two descriptors of a map
	// exclude each other.
	anon *vfs.Inode
}

type bpfAttach struct {
	target *vfs.Inode // the cgroup
	typ    uint32
}

func (k *Kernel) bpf() *bpfState {
	k.bpfOnce.Do(func() {
		k.bpfs = &bpfState{maps: map[uint32]*bpfMap{}, progs: map[uint32]*bpfProg{}, btfs: map[uint32]*bpfBtf{},
			attached: map[bpfAttach][]uint32{}, fss: map[*vfs.FS]bool{}, anon: vfs.NewInode(vfs.NewFS(""), S_IFREG|0o600)}
	})
	return k.bpfs
}

func (s *bpfState) id() uint32 { s.nextID++; return s.nextID }

// bpfObj is a map, a program, BTF or a link: what a bpf fd refers to and
// a pinned file stands for.
type bpfObj interface{ objID() uint32 }

type bpfMap struct {
	id                                  uint32
	typ, keySize, valueSize, maxEntries uint32
	flags                               uint32
	name                                [16]byte
	btfID, btfKey, btfValue             uint32
	mu                                  sync.Mutex
	vals                                map[string][]byte
	order                               []string // keys in insertion order, for GET_NEXT_KEY
	frozen                              bool
	ring                                *mm.SharedObject // ring buffer pages
}

type bpfProg struct {
	id, typ, attachType uint32
	name                [16]byte
	insns               int
	tag                 [8]byte
}

type bpfBtf struct {
	id   uint32
	data []byte
}

type bpfLink struct{ id uint32 }

func (m *bpfMap) objID() uint32  { return m.id }
func (p *bpfProg) objID() uint32 { return p.id }
func (b *bpfBtf) objID() uint32  { return b.id }
func (l *bpfLink) objID() uint32 { return l.id }

// arrayLike maps have all their keys, 0 to max_entries-1, from the start.
func (m *bpfMap) arrayLike() bool {
	switch m.typ {
	case bpfMapArray, bpfMapPercpuArray, bpfMapProgArray, bpfMapPerfEvent, bpfMapCgroupArray,
		bpfMapArrayOfMaps, bpfMapDevmap, bpfMapCpumap, bpfMapXskmap:
		return true
	}
	return false
}

func (m *bpfMap) percpu() bool {
	return m.typ == bpfMapPercpuHash || m.typ == bpfMapPercpuArray || m.typ == bpfMapLruPercpuHash
}

// valueLen is what lookups and updates copy: a value for each possible CPU
// of per-CPU maps, each rounded up to 8 bytes.
func (m *bpfMap) valueLen() int {
	if m.percpu() {
		return int((m.valueSize+7)&^7) * runtime.NumCPU()
	}
	return int(m.valueSize)
}

// bpfFile is an open bpf object.
type bpfFile struct {
	fileBase
	obj bpfObj
}

func (f *bpfFile) Stat(*File) (Stat, error) {
	return Stat{Mode: S_IFREG | 0o600, Nlink: 1, Blksize: 4096, Ino: uint64(f.obj.objID())}, nil
}

// Mmap maps a ring buffer: the consumer's page, the producer's, then the
// data (which Linux maps twice in a row, to read records across its end;
// nothing writes it here).
func (f *bpfFile) Mmap(off, length uint64) (*mm.SharedObject, uint64, error) {
	m, ok := f.obj.(*bpfMap)
	if !ok || m.ring == nil {
		return nil, 0, ENODEV
	}
	return m.ring, off, nil
}

// Readiness is that of a map as on Linux (bpf_map_poll): a ring buffer is
// readable when its producer wrote records, which never happens here (no
// program runs), and other maps have no poll: POLLERR. It was the default,
// readable: system_server's loops that wait on ring buffers for events
// (epoll) ran without a stop, two CPUs' worth.
func (f *bpfFile) Readiness(mask uint32) uint32 {
	m, ok := f.obj.(*bpfMap)
	if !ok {
		return f.fileBase.Readiness(mask)
	}
	if m.ring != nil {
		return 0
	}
	return POLLERR
}

func (t *Thread) bpfFD(o bpfObj, kind string) uint64 {
	f := NewFile(&bpfFile{obj: o}, nil, O_RDWR, "anon_inode:bpf-"+kind)
	f.anon = t.P.k.bpf().anon
	return t.newFD(f, true)
}

func (t *Thread) bpfObjOf(fd uint32) (bpfObj, error) {
	f, err := t.getFile(int(int32(fd)))
	if err != nil {
		return nil, err
	}
	defer f.DecRef()
	if b, ok := f.Ops.(devFile); ok {
		if bf, ok := b.FileOps.(*bpfFile); ok {
			return bf.obj, nil
		}
	}
	if bf, ok := f.Ops.(*bpfFile); ok {
		return bf.obj, nil
	}
	return nil, EINVAL
}

func (t *Thread) bpfMapOf(fd uint32) (*bpfMap, error) {
	o, err := t.bpfObjOf(fd)
	if err != nil {
		return nil, err
	}
	m, ok := o.(*bpfMap)
	if !ok {
		return nil, EINVAL
	}
	return m, nil
}

func (t *Thread) sysBpf(cmd int, attr, size uint64) uint64 {
	if !t.P.k.Android {
		return errno(EPERM) // like Docker's containers
	}
	// As in Linux 6: making maps, programs and BTF, attaching and walking
	// all objects need privilege; using what one has an fd of, or a pin
	// one may open, does not (netd does so as a system user).
	switch cmd {
	case bpfMapCreate, bpfProgLoad, bpfBtfLoad, bpfProgAttach, bpfProgDetach, bpfProgQuery, bpfLinkCreate,
		bpfRawTracepointOpen, bpfMapGetNextID, bpfProgGetNextID, bpfBtfGetNextID, bpfMapGetFdByID,
		bpfProgGetFdByID, bpfBtfGetFdByID:
		// Attaching to a cgroup takes CAP_NET_ADMIN (netd has it). Maps
		// anyone may make once kernel.unprivileged_bpf_disabled is 0, as
		// Android's bpfloader makes it (SELinux decides there): Android
		// 17's netd makes one, without CAP_BPF.
		cgroup := cmd == bpfProgAttach || cmd == bpfProgDetach || cmd == bpfProgQuery
		unprivMap := cmd == bpfMapCreate && t.P.k.sysctls.get("kernel.unprivileged_bpf_disabled") == "0"
		if !t.capable(capSysAdmin) && !t.capable(capBPF) && !(cgroup && t.capable(capNetAdmin)) && !unprivMap {
			return errno(EPERM)
		}
	}
	a := make([]byte, 128)
	if size > uint64(len(a)) {
		size = uint64(len(a))
	}
	if err := t.P.MM.CopyIn(attr, a[:size]); err != nil {
		return errno(EFAULT)
	}
	le := binary.LittleEndian
	u32 := func(o int) uint32 { return le.Uint32(a[o:]) }
	u64 := func(o int) uint64 { return le.Uint64(a[o:]) }
	s := t.P.k.bpf()
	switch cmd {
	case bpfMapCreate:
		m := &bpfMap{typ: u32(0), keySize: u32(4), valueSize: u32(8), maxEntries: u32(12), flags: u32(16),
			btfID: u32(48), btfKey: u32(52), btfValue: u32(56), vals: map[string][]byte{}}
		copy(m.name[:], a[28:44])
		if m.typ == bpfMapDevmap || m.typ == bpfMapDevmapHash || m.typ == bpfMapCpumap {
			m.flags |= bpfRdonlyProg // as Linux makes them: programs only read them
		}
		switch {
		case m.typ == bpfMapRingbuf:
			if m.keySize != 0 || m.valueSize != 0 || m.maxEntries == 0 || m.maxEntries&(m.maxEntries-1) != 0 {
				return errno(EINVAL)
			}
			m.ring = mm.NewSharedObject(t.P.k.M.Mem, nil)
		case m.typ == bpfMapSkStorage || m.typ == bpfMapInodeStorage || m.typ == bpfMapTaskStorage || m.typ == bpfMapCgrpStorage:
			if m.maxEntries != 0 || m.keySize != 4 || m.valueSize == 0 {
				return errno(EINVAL)
			}
		case m.maxEntries == 0 || m.keySize == 0 && m.typ != bpfMapArray:
			return errno(EINVAL)
		case m.arrayLike() && m.keySize != 4:
			return errno(EINVAL)
		}
		s.mu.Lock()
		m.id = s.id()
		s.maps[m.id] = m
		s.mu.Unlock()
		return t.bpfFD(m, "map")
	case bpfMapLookupElem, bpfMapLookupAndDelete:
		m, err := t.bpfMapOf(u32(0))
		if err != nil {
			return errno(err)
		}
		key := make([]byte, m.keySize)
		if t.P.MM.CopyIn(u64(8), key) != nil {
			return errno(EFAULT)
		}
		v, err := m.lookup(key)
		if err != nil {
			return errno(err)
		}
		if t.P.MM.CopyOut(u64(16), v) != nil {
			return errno(EFAULT)
		}
		if cmd == bpfMapLookupAndDelete {
			m.delete(key)
		}
		return 0
	case bpfMapUpdateElem:
		m, err := t.bpfMapOf(u32(0))
		if err != nil {
			return errno(err)
		}
		key, val := make([]byte, m.keySize), make([]byte, m.valueLen())
		if t.P.MM.CopyIn(u64(8), key) != nil || t.P.MM.CopyIn(u64(16), val) != nil {
			return errno(EFAULT)
		}
		return errno(m.update(key, val, u64(24)))
	case bpfMapDeleteElem:
		m, err := t.bpfMapOf(u32(0))
		if err != nil {
			return errno(err)
		}
		key := make([]byte, m.keySize)
		if t.P.MM.CopyIn(u64(8), key) != nil {
			return errno(EFAULT)
		}
		return errno(m.delete(key))
	case bpfMapGetNextKey:
		m, err := t.bpfMapOf(u32(0))
		if err != nil {
			return errno(err)
		}
		var key []byte
		if u64(8) != 0 {
			key = make([]byte, m.keySize)
			if t.P.MM.CopyIn(u64(8), key) != nil {
				return errno(EFAULT)
			}
		}
		next, err := m.nextKey(key)
		if err != nil {
			return errno(err)
		}
		return errno(t.P.MM.CopyOut(u64(16), next))
	case bpfMapFreeze:
		m, err := t.bpfMapOf(u32(0))
		if err != nil {
			return errno(err)
		}
		m.mu.Lock()
		m.frozen = true
		m.mu.Unlock()
		return 0
	case bpfProgLoad:
		p := &bpfProg{typ: u32(0), insns: int(u32(4)), attachType: u32(68)}
		copy(p.name[:], a[48:64])
		if p.insns == 0 {
			return errno(EINVAL)
		}
		insns := make([]byte, 8*min(p.insns, 1<<20))
		if t.P.MM.CopyIn(u64(8), insns) != nil {
			return errno(EFAULT)
		}
		copy(p.tag[:], sha1Tag(insns))
		s.mu.Lock()
		p.id = s.id()
		s.progs[p.id] = p
		s.mu.Unlock()
		return t.bpfFD(p, "prog")
	case bpfBtfLoad:
		n := u32(16)
		if n == 0 || n > 16<<20 {
			return errno(EINVAL)
		}
		b := &bpfBtf{data: make([]byte, n)}
		if t.P.MM.CopyIn(u64(0), b.data) != nil {
			return errno(EFAULT)
		}
		s.mu.Lock()
		b.id = s.id()
		s.btfs[b.id] = b
		s.mu.Unlock()
		return t.bpfFD(b, "btf")
	case bpfObjPin:
		o, err := t.bpfObjOf(u32(8))
		if err != nil {
			return errno(err)
		}
		return errno(t.bpfPin(u64(0), o))
	case bpfObjGet:
		p, err := t.str(u64(0))
		if err != nil {
			return errno(err)
		}
		n, err := t.lookupAt(AT_FDCWD, p, true, 0)
		if err != nil {
			return errno(err)
		}
		pin, ok := n.Dev.(bpfPin)
		if !ok {
			return errno(EINVAL)
		}
		// file_flags: BPF_F_RDONLY (1<<3), BPF_F_WRONLY (1<<4).
		want := uint32(6)
		switch u32(12) & (1<<3 | 1<<4) {
		case 1 << 3:
			want = 4
		case 1 << 4:
			want = 2
		}
		if err := t.access(n, want); err != nil {
			return errno(err)
		}
		return t.bpfFD(pin.obj, "obj")
	case bpfProgAttach, bpfProgDetach:
		target, err := t.fileInode(int(int32(u32(0))))
		if err != nil {
			return errno(err)
		}
		at := bpfAttach{target, u32(8)}
		s.mu.Lock()
		defer s.mu.Unlock()
		if cmd == bpfProgDetach {
			delete(s.attached, at)
			return 0
		}
		o, err := t.bpfObjOf(u32(4))
		if err != nil {
			return errno(err)
		}
		p, ok := o.(*bpfProg)
		if !ok {
			return errno(EINVAL)
		}
		// Without BPF_F_ALLOW_MULTI the program replaces what was there.
		if u32(12)&2 != 0 {
			s.attached[at] = append(s.attached[at], p.id)
		} else {
			s.attached[at] = []uint32{p.id}
		}
		return 0
	case bpfProgQuery:
		target, err := t.fileInode(int(int32(u32(0))))
		if err != nil {
			return errno(err)
		}
		s.mu.Lock()
		ids := append([]uint32(nil), s.attached[bpfAttach{target, u32(4)}]...)
		s.mu.Unlock()
		room := u32(24)
		le.PutUint32(a[24:], uint32(len(ids)))
		if err := t.P.MM.CopyOut(attr+24, a[24:28]); err != nil {
			return errno(EFAULT)
		}
		if p := u64(16); p != 0 && len(ids) > 0 {
			if uint32(len(ids)) > room {
				return errno(ENOSPC)
			}
			var b []byte
			for _, id := range ids {
				b = le.AppendUint32(b, id)
			}
			return errno(t.P.MM.CopyOut(p, b))
		}
		return 0
	case bpfLinkCreate, bpfRawTracepointOpen:
		// Attached to nothing that runs: a link that holds the program.
		s.mu.Lock()
		l := &bpfLink{id: s.id()}
		s.mu.Unlock()
		return t.bpfFD(l, "link")
	case bpfMapGetNextID, bpfProgGetNextID, bpfBtfGetNextID:
		s.mu.Lock()
		var ids []uint32
		switch cmd {
		case bpfMapGetNextID:
			for id := range s.maps {
				ids = append(ids, id)
			}
		case bpfProgGetNextID:
			for id := range s.progs {
				ids = append(ids, id)
			}
		default:
			for id := range s.btfs {
				ids = append(ids, id)
			}
		}
		s.mu.Unlock()
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		for _, id := range ids {
			if id > u32(0) {
				le.PutUint32(a[4:], id)
				return errno(t.P.MM.CopyOut(attr+4, a[4:8]))
			}
		}
		return errno(ENOENT)
	case bpfMapGetFdByID, bpfProgGetFdByID, bpfBtfGetFdByID:
		s.mu.Lock()
		var o bpfObj
		switch cmd {
		case bpfMapGetFdByID:
			if m := s.maps[u32(0)]; m != nil {
				o = m
			}
		case bpfProgGetFdByID:
			if p := s.progs[u32(0)]; p != nil {
				o = p
			}
		default:
			if b := s.btfs[u32(0)]; b != nil {
				o = b
			}
		}
		s.mu.Unlock()
		if o == nil {
			return errno(ENOENT)
		}
		return t.bpfFD(o, "obj")
	case bpfObjGetInfoByFd:
		o, err := t.bpfObjOf(u32(0))
		if err != nil {
			return errno(err)
		}
		info := bpfInfo(o)
		n := min(int(u32(4)), len(info))
		if t.P.MM.CopyOut(u64(8), info[:n]) != nil {
			return errno(EFAULT)
		}
		le.PutUint32(a[4:], uint32(n))
		return errno(t.P.MM.CopyOut(attr+4, a[4:8]))
	}
	t.P.k.Unsupported("bpf command " + itoa(cmd))
	return errno(EINVAL)
}

// bpfInfo is struct bpf_map_info, bpf_prog_info or bpf_btf_info.
func bpfInfo(o bpfObj) []byte {
	le := binary.LittleEndian
	switch o := o.(type) {
	case *bpfMap:
		b := make([]byte, 88)
		le.PutUint32(b[0:], o.typ)
		le.PutUint32(b[4:], o.id)
		le.PutUint32(b[8:], o.keySize)
		le.PutUint32(b[12:], o.valueSize)
		le.PutUint32(b[16:], o.maxEntries)
		le.PutUint32(b[20:], o.flags)
		copy(b[24:40], o.name[:])
		le.PutUint32(b[64:], o.btfID)
		le.PutUint32(b[68:], o.btfKey)
		le.PutUint32(b[72:], o.btfValue)
		return b
	case *bpfProg:
		b := make([]byte, 228)
		le.PutUint32(b[0:], o.typ)
		le.PutUint32(b[4:], o.id)
		copy(b[8:16], o.tag[:])
		// jited_prog_len: bacon runs programs as they are, which is
		// what a JIT is to their loaders. Android 17's NetBpfLoad stops
		// at a program the kernel did not JIT, and the boot with it.
		le.PutUint32(b[16:], uint32(8*o.insns))
		le.PutUint32(b[20:], uint32(8*o.insns)) // xlated_prog_len
		copy(b[64:80], o.name[:])
		return b
	case *bpfBtf:
		b := make([]byte, 32)
		le.PutUint32(b[8:], uint32(len(o.data)))
		le.PutUint32(b[12:], o.id)
		return b
	}
	b := make([]byte, 16) // struct bpf_link_info: type, id
	le.PutUint32(b[4:], o.objID())
	return b
}

// sha1Tag is the tag of a program: the first bytes of a hash of its code.
func sha1Tag(insns []byte) []byte {
	var h [8]byte
	for i, c := range insns {
		h[i%8] = h[i%8]*31 + c
	}
	return h[:]
}

// bpfPin is the file of a pinned object in bpffs.
type bpfPin struct{ obj bpfObj }

func (p bpfPin) Open(int) (any, error) { return nil, EPERM } // only BPF_OBJ_GET opens it

// bpfPin makes a file at the path, in a bpffs, that stands for o.
func (t *Thread) bpfPin(pathAddr uint64, o bpfObj) error {
	p, err := t.str(pathAddr)
	if err != nil {
		return err
	}
	dir, name, _, err := t.parentAt(AT_FDCWD, p)
	if err != nil {
		return err
	}
	if !t.P.k.bpf().isBpfFS(dir.FS) {
		return EPERM
	}
	if dir.Child(name) != nil {
		return EEXIST
	}
	n := vfs.NewInode(dir.FS, S_IFREG|0o600)
	n.UID, n.GID = t.creds()
	n.Dev = bpfPin{o}
	dir.SetChild(name, n)
	return nil
}

func (s *bpfState) isBpfFS(fs *vfs.FS) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fss[fs]
}

// newBpfFS makes the root of a bpffs mount.
func (k *Kernel) newBpfFS() *vfs.Inode {
	root := vfs.NewDir(vfs.NewFS(""), 0o1777) // as Linux makes it
	if k.Android {
		s := k.bpf()
		s.mu.Lock()
		s.fss[root.FS] = true
		s.mu.Unlock()
	}
	return root
}

func (m *bpfMap) index(key []byte) (uint32, error) {
	i := binary.LittleEndian.Uint32(key)
	if i >= m.maxEntries {
		return 0, ENOENT
	}
	return i, nil
}

func (m *bpfMap) lookup(key []byte) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.typ == bpfMapLpmTrie {
		return m.lpmLookup(key)
	}
	if m.arrayLike() {
		if _, err := m.index(key); err != nil {
			return nil, err
		}
	}
	v, ok := m.vals[string(key)]
	if !ok {
		if m.arrayLike() {
			return make([]byte, m.valueLen()), nil
		}
		return nil, ENOENT
	}
	return v, nil
}

func (m *bpfMap) update(key, val []byte, flags uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.frozen {
		return EPERM
	}
	_, have := m.vals[string(key)]
	if m.arrayLike() {
		if _, err := m.index(key); err != nil {
			return E2BIG
		}
		have = true
	}
	switch {
	case flags&3 == bpfNoExist && have:
		return EEXIST
	case flags&3 == bpfExist && !have:
		return ENOENT
	case !have && uint32(len(m.vals)) >= m.maxEntries:
		return E2BIG
	}
	if _, ok := m.vals[string(key)]; !ok {
		m.order = append(m.order, string(key))
	}
	m.vals[string(key)] = val
	return nil
}

func (m *bpfMap) delete(key []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.arrayLike() {
		return EINVAL
	}
	if _, ok := m.vals[string(key)]; !ok {
		return ENOENT
	}
	delete(m.vals, string(key))
	for i, k := range m.order {
		if k == string(key) {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	return nil
}

// nextKey is the key after key, or the first if key is nil or not there.
func (m *bpfMap) nextKey(key []byte) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.arrayLike() {
		i := uint32(0)
		if key != nil {
			if j := binary.LittleEndian.Uint32(key); j < m.maxEntries {
				i = j + 1
			}
		}
		if i >= m.maxEntries {
			return nil, ENOENT
		}
		return binary.LittleEndian.AppendUint32(nil, i), nil
	}
	i := 0
	if key != nil {
		for j, k := range m.order {
			if k == string(key) {
				i = j + 1
				break
			}
		}
	}
	if i >= len(m.order) {
		return nil, ENOENT
	}
	return []byte(m.order[i]), nil
}

// lpmLookup finds the entry whose prefix is the longest that covers the
// key (prefix length in bits, then the data).
func (m *bpfMap) lpmLookup(key []byte) ([]byte, error) {
	want := binary.LittleEndian.Uint32(key)
	data := key[4:]
	best, bestLen := []byte(nil), -1
	for k, v := range m.vals {
		plen := int(binary.LittleEndian.Uint32([]byte(k)))
		if plen > int(want) || plen <= bestLen || !prefixMatch([]byte(k)[4:], data, plen) {
			continue
		}
		best, bestLen = v, plen
	}
	if best == nil {
		return nil, ENOENT
	}
	return best, nil
}

func prefixMatch(a, b []byte, bits int) bool {
	full := bits / 8
	if full > len(a) || full > len(b) || !bytes.Equal(a[:full], b[:full]) {
		return false
	}
	if rest := bits % 8; rest != 0 {
		mask := byte(0xff << (8 - rest))
		return full < len(a) && full < len(b) && a[full]&mask == b[full]&mask
	}
	return true
}

// The attach types of cgroup getsockopt and setsockopt programs.
const (
	bpfCgroupGetsockopt = 21
	bpfCgroupSetsockopt = 22
)

// bpfAttachedType reports whether a program is attached as typ anywhere.
func (k *Kernel) bpfAttachedType(typ uint32) bool {
	s := k.bpf()
	s.mu.Lock()
	defer s.mu.Unlock()
	for at, ids := range s.attached {
		if at.typ == typ && len(ids) > 0 {
			return true
		}
	}
	return false
}

// netdSockoptMagic is the option that Android's netd asks of its cgroup
// getsockopt program (getsockopt/prog in netd.o): bacon keeps BPF programs
// but runs none, and netd aborts at boot (Android 15 and later) if the
// program does not answer. For SOL_SOCKET the program answers 8 bytes of
// the socket's storage, 0 for a socket that has none, and EINVAL if there is
// no room for them; that is what netd checks.
const netdSockoptMagic = 0x0ad01d01

func (t *Thread) netdSockopt(val, lenp uint64) uint64 {
	b := make([]byte, 4)
	if t.P.MM.CopyIn(lenp, b) != nil {
		return errno(EFAULT)
	}
	if binary.LittleEndian.Uint32(b) < 8 {
		return errno(EINVAL)
	}
	if t.P.MM.CopyOut(val, make([]byte, 8)) != nil {
		return errno(EFAULT)
	}
	return errno(t.P.MM.CopyOut(lenp, binary.LittleEndian.AppendUint32(nil, 8)))
}

// For a TCP socket, netd's programs keep a byte of the socket's storage,
// 1 when the socket is made (inet_create), which only root (netd) reads
// (getsockopt) and sets (setsockopt, to 0 or 1); EINVAL without room for it.
func (t *Thread) netdGetsockopt(s *socket, val, lenp uint64) uint64 {
	if t.P.Creds.EUID != 0 {
		return errno(EPERM)
	}
	b := make([]byte, 4)
	if t.P.MM.CopyIn(lenp, b) != nil {
		return errno(EFAULT)
	}
	if binary.LittleEndian.Uint32(b) < 1 {
		return errno(EINVAL)
	}
	v := byte(1)
	if s.netdOff.Load() {
		v = 0
	}
	if t.P.MM.CopyOut(val, []byte{v}) != nil {
		return errno(EFAULT)
	}
	return errno(t.P.MM.CopyOut(lenp, binary.LittleEndian.AppendUint32(nil, 1)))
}

func (t *Thread) netdSetsockopt(s *socket, val, vlen uint64) uint64 {
	if t.P.Creds.EUID != 0 {
		return errno(EPERM)
	}
	if vlen < 1 {
		return errno(EINVAL)
	}
	b := make([]byte, 1)
	if t.P.MM.CopyIn(val, b) != nil {
		return errno(EFAULT)
	}
	s.netdOff.Store(b[0] == 0)
	return 0
}
