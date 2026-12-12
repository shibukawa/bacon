def patch(p, pairs):
    s = open(p, encoding='utf-8').read()
    for old, new in pairs:
        assert old in s, (p, old)
        s = s.replace(old, new, 1)
    open(p, 'w', encoding='utf-8').write(s)

patch('internal/mm/mm.go', [
    ("""type SharedObject struct {
	mu    sync.Mutex
	pages map[uint64]uint64 // page index -> PA (holding one ref)
	file  Backing
	phys  Phys
}""", """type SharedObject struct {
	mu    sync.Mutex
	pages map[uint64]uint64 // page index -> PA (holding one ref)
	file  Backing
	wfile FileWriter // write-back target for MAP_SHARED file mappings
	phys  Phys
}

// FileWriter is a file that shared mappings write back to.
type FileWriter interface {
	WriteAt(p []byte, off int64) (int, error)
	Size() int64
}

// SetWriter enables write-back of mapped pages to w.
func (o *SharedObject) SetWriter(w FileWriter) {
	o.mu.Lock()
	o.wfile = w
	o.mu.Unlock()
}

// WriteBack stores resident pages into the file (up to its size).
func (o *SharedObject) WriteBack() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.wfile == nil {
		return
	}
	size := o.wfile.Size()
	for idx, pa := range o.pages {
		off := int64(idx * PageSize)
		if off >= size {
			continue
		}
		n := min(int64(PageSize), size-off)
		o.wfile.WriteAt(o.phys.Page(pa)[:n], off)
	}
}

// Update copies data written through write(2) into resident pages so that
// mappings observe it.
func (o *SharedObject) Update(p []byte, off int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for len(p) > 0 {
		idx := uint64(off) / PageSize
		in := int(uint64(off) % PageSize)
		n := min(len(p), PageSize-in)
		if pa, ok := o.pages[idx]; ok {
			copy(o.phys.Page(pa)[in:], p[:n])
		}
		p = p[n:]
		off += int64(n)
	}
}

// Drop forgets resident pages beyond size (truncate).
func (o *SharedObject) HasWriter() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.wfile != nil
}"""),
    ("""	as.vmas = out
	removed := false
	as.tables.Range(start, end, func(va, d uint64) {""", """	as.vmas = out
	for _, v := range dirtyObjs(as, start, end) {
		v.WriteBack()
	}
	removed := false
	as.tables.Range(start, end, func(va, d uint64) {"""),
    ("""func (as *AddressSpace) unmapLocked(start, end uint64) {
	var out []*VMA""", """// dirtyObjs lists file-backed shared objects mapped in [start,end).
func dirtyObjs(as *AddressSpace, start, end uint64) []*SharedObject {
	seen := map[*SharedObject]bool{}
	var out []*SharedObject
	for _, v := range as.vmas {
		if v.Shared != nil && v.Start < end && v.End > start && !seen[v.Shared] && v.Shared.HasWriter() {
			seen[v.Shared] = true
			out = append(out, v.Shared)
		}
	}
	return out
}

// Sync writes back shared file mappings in a range (msync).
func (as *AddressSpace) Sync(start, length uint64) {
	as.mu.Lock()
	objs := dirtyObjs(as, start, start+length)
	as.mu.Unlock()
	for _, o := range objs {
		o.WriteBack()
	}
}

func (as *AddressSpace) unmapLocked(start, end uint64) {
	objs := dirtyObjs(as, start, end)
	defer func() {
		for _, o := range objs {
			o.WriteBack()
		}
	}()
	var out []*VMA"""),
])

# The second replacement above put a WriteBack before page removal; the
# deferred one covers it, so remove the duplicate loop.
p = 'internal/mm/mm.go'
s = open(p, encoding='utf-8').read()
s = s.replace("""	as.vmas = out
	for _, v := range dirtyObjs(as, start, end) {
		v.WriteBack()
	}
	removed := false""", """	as.vmas = out
	removed := false""")
open(p, 'w', encoding='utf-8').write(s)

patch('internal/kernel/procfs.go', [
    ("""	if o, ok := k.sharedObjs[f.Inode]; ok {
		return o
	}
	k.Unsupported("MAP_SHARED file write-back")
	o := mm.NewSharedObject(k.M.Mem, inodeReader{f.Inode.Data})
	k.sharedObjs[f.Inode] = o
	return o""", """	o, ok := k.sharedObjs[f.Inode]
	if !ok {
		o = mm.NewSharedObject(k.M.Mem, inodeReader{f.Inode.Data})
		k.sharedObjs[f.Inode] = o
	}
	if f.Writable() && !o.HasWriter() {
		if w, err := f.Inode.Writable(); err == nil {
			o.SetWriter(w)
		}
	}
	return o"""),
])
s = open('internal/kernel/procfs.go', encoding='utf-8').read()
s += '''
// sharedObject returns the page cache object of an inode if it is mmapped.
func (k *Kernel) sharedObject(n *vfs.Inode) *mm.SharedObject {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.sharedObjs[n]
}
'''
open('internal/kernel/procfs.go', 'w', encoding='utf-8').write(s)

patch('internal/kernel/files.go', [
    ("""	if off < 0 {
		return 0, EINVAL
	}
	n, err := r.ino.Data.ReadAt(p, off)""", """	if off < 0 {
		return 0, EINVAL
	}
	if o := t.P.k.sharedObject(r.ino); o != nil {
		o.WriteBack() // make mmap writes visible to read(2)
	}
	n, err := r.ino.Data.ReadAt(p, off)"""),
    ("""	n, err := w.WriteAt(p, off)
	if err != nil {
		return n, EIO
	}""", """	n, err := w.WriteAt(p, off)
	if err != nil {
		return n, EIO
	}
	if o := t.P.k.sharedObject(r.ino); o != nil {
		o.Update(p[:n], off)
	}"""),
])
patch('internal/kernel/syscall.go', [
    ("""	case SYS_MSYNC, SYS_MLOCK, SYS_MUNLOCK, SYS_FADVISE64:
		return 0""", """	case SYS_MSYNC:
		p.MM.Sync(a0, a1)
		return 0
	case SYS_MLOCK, SYS_MUNLOCK, SYS_FADVISE64:
		return 0"""),
])
print("ok")
