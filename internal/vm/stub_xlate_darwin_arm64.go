package vm

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"github.com/shibukawa/bacon/internal/a64"
	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/mach"
	"github.com/shibukawa/bacon/internal/xlate"
)

// Programs at low addresses. The stub cannot map anything below 4 GB, so
// the code of such a program (Go's static executables, at 0x10000) runs
// translated (internal/xlate): the translation at xlate.CodeVA, its table
// of indirect branches at xlate.TableBase, and the program's memory below
// 4 GB at its alias, xlate.AliasBase above. Registers keep the program's
// own addresses, PCs included: the CPU's PC is converted on the way in and
// out of the stub.

// stubXlate is a translation, ready to be mapped into stubs.
type stubXlate struct {
	im      *xlate.Image
	code    mach.Port
	codeLen uint64
	table   mach.Port
	tableVA uint64
	tableN  uint64
}

// Translate translates the code of a program fixed at low addresses, text
// at textVA, for the stub backend; nil if the machine is not one. allRegs
// is for code that may use x18 (any but Go's: xlate.Options.AllRegs), but
// for goRanges (xlate.Options.Go). The result goes to the address space
// (mm.AddressSpace.SetNative).
func (m *Machine) Translate(textVA uint64, text []byte, allRegs bool, goRanges [][2]uint64) (any, error) {
	if m.st == nil || stubNoXlate == "1" || allRegs && stubNoXlate == "c" {
		return nil, nil
	}
	return m.st.translate(textVA, text, xlate.Options{FastSVC: m.st.fast.mem != nil, AllRegs: allRegs, Go: goRanges})
}

// stubNoXlate interprets programs at low addresses instead, for diagnosis:
// BACON_STUB_NOXLATE=1 all of them, =c all but Go's.
var stubNoXlate = os.Getenv("BACON_STUB_NOXLATE")

func (sm *stubMachine) translate(textVA uint64, text []byte, opts xlate.Options) (*stubXlate, error) {
	h := sha256.New()
	binary.Write(h, binary.LittleEndian, [3]uint64{xlate.Version, textVA, uint64(len(text))})
	if opts.FastSVC {
		h.Write([]byte{1})
	}
	if opts.AllRegs {
		h.Write([]byte{2})
		binary.Write(h, binary.LittleEndian, opts.Go)
	}
	h.Write(text)
	var key [32]byte
	h.Sum(key[:0])
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if x, ok := sm.xlates[key]; ok {
		return x, nil
	}
	im := sm.cached(key, text, textVA, opts)
	if im == nil {
		var err error
		if im, err = xlate.Translate(text, textVA, opts); err != nil {
			return nil, err
		}
		sm.cache(key, im)
	}
	x := &stubXlate{im: im}
	code := make([]byte, 4*len(im.Code))
	for i, w := range im.Code {
		binary.LittleEndian.PutUint32(code[4*i:], w)
	}
	var err error
	if x.code, x.codeLen, err = entryWith(code, 0); err != nil {
		return nil, err
	}
	// The table, in whole blocks: the entries around the program's own
	// lead to their addresses as they are, where the thread faults and is
	// interpreted (code outside the text, the program's or not).
	at := xlate.TableBase + 2*textVA
	x.tableVA = at &^ blockMask
	table := im.Table()
	end := (at + uint64(len(table)) + blockMask) &^ blockMask
	full := make([]byte, end-x.tableVA)
	for o := uint64(0); o < uint64(len(full)); o += 8 {
		binary.LittleEndian.PutUint64(full[o:], (x.tableVA+o-xlate.TableBase)/2)
	}
	copy(full[at-x.tableVA:], table)
	if x.table, x.tableN, err = entryWith(full, 0); err != nil {
		mach.Deallocate(x.code)
		return nil, err
	}
	if sm.xlates == nil {
		sm.xlates = map[[32]byte]*stubXlate{}
	}
	sm.xlates[key] = x
	return x, nil
}

// TextRange is the program's code that was translated (for checkpoints:
// kernel's translateLow is made again on restore), with bit 63 of va set
// for AllRegs.
func (x *stubXlate) TextRange() (va, n uint64) {
	va = x.im.TextVA
	if x.im.Opts.AllRegs {
		va |= 1 << 63
	}
	return va, uint64(len(x.im.Text))
}

// GoRanges is the translation's xlate.Options.Go (for checkpoints).
func (x *stubXlate) GoRanges() [][2]uint64 { return x.im.Opts.Go }

// Where the heap of a program translated with AllRegs goes, and the lowest
// address that a hint of mmap may give: above the alias, where the
// translation uses addresses as they are (xlate's aliasOf), and so do the
// shared libraries of a program linked dynamically, which run as they are
// and cannot reach memory below 4 GB.
const (
	xlateBrk     = 0x5000_0000_0000
	xlateHintMin = aliasEnd
)

// Heap tells kernel where the program's heap goes (kernel's heapMover).
func (x *stubXlate) Heap() (brk, hintMin uint64, ok bool) {
	return xlateBrk, xlateHintMin, x.im.Opts.AllRegs
}

// The cache of translations on disk: by key, the translated code, where
// each instruction's translation starts, and xlate.Image.Direct.
const xlateMagic = "BACONXL2"

func (sm *stubMachine) cachePath(key [32]byte) string {
	return filepath.Join(sm.xlateDir, hex.EncodeToString(key[:]))
}

func (sm *stubMachine) cached(key [32]byte, text []byte, textVA uint64, opts xlate.Options) *xlate.Image {
	if sm.xlateDir == "" {
		return nil
	}
	b, err := os.ReadFile(sm.cachePath(key))
	if err != nil || len(b) < 20 || string(b[:8]) != xlateMagic {
		return nil
	}
	le := binary.LittleEndian
	nc, ns, nd := uint64(le.Uint32(b[8:])), uint64(le.Uint32(b[12:])), uint64(le.Uint32(b[16:]))
	if uint64(len(b)) != 20+4*(nc+ns+nd) {
		return nil
	}
	words := func(b []byte) []uint32 {
		w := make([]uint32, len(b)/4)
		for i := range w {
			w[i] = le.Uint32(b[4*i:])
		}
		return w
	}
	b = b[20:]
	im, err := xlate.Load(text, textVA, opts, words(b[:4*nc]), words(b[4*nc:4*(nc+ns)]), words(b[4*(nc+ns):]))
	if err != nil {
		return nil
	}
	return im
}

func (sm *stubMachine) cache(key [32]byte, im *xlate.Image) {
	if sm.xlateDir == "" || os.MkdirAll(sm.xlateDir, 0o755) != nil {
		return
	}
	le := binary.LittleEndian
	b := make([]byte, 20, 20+4*(len(im.Code)+len(im.Starts)+len(im.Direct)))
	copy(b, xlateMagic)
	le.PutUint32(b[8:], uint32(len(im.Code)))
	le.PutUint32(b[12:], uint32(len(im.Starts)))
	le.PutUint32(b[16:], uint32(len(im.Direct)))
	for _, s := range [][]uint32{im.Code, im.Starts, im.Direct} {
		for _, w := range s {
			b = le.AppendUint32(b, w)
		}
	}
	f, err := os.CreateTemp(sm.xlateDir, "tmp-*")
	if err != nil {
		return
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil || os.Rename(f.Name(), sm.cachePath(key)) != nil {
		os.Remove(f.Name())
	}
}

// entryWith makes a memory entry with b at off, a multiple of blocks long.
func entryWith(b []byte, off uint64) (mach.Port, uint64, error) {
	n := (off + uint64(len(b)) + blockMask) &^ blockMask
	e, err := mach.NewMemoryEntry(n)
	if err != nil {
		return 0, 0, err
	}
	m, err := mach.MapLocal(e, 0, n)
	if err != nil {
		mach.Deallocate(e)
		return 0, 0, err
	}
	copy(m[off:], b)
	mach.ICacheInvalidate(unsafe.Pointer(&m[0]), len(m))
	mach.UnmapLocal(m)
	return e, n, nil
}

// xlateOf returns the translation of the address space's program, if any.
func xlateOf(as any) *stubXlate {
	n, ok := as.(interface{ Native() any })
	if !ok {
		return nil
	}
	x, _ := n.Native().(*stubXlate)
	return x
}

// mapXlate maps the translation of p's program, if it has one.
func (s *stubProc) mapXlate(v *VCPU) {
	x := xlateOf(v.TLB)
	if x == s.xl && (x == nil || s.xlMapped) {
		return
	}
	s.xl, s.xlMapped = x, false
	if x == nil {
		return
	}
	if _, err := mach.Map(s.stub.Task, xlate.CodeVA, x.codeLen, mach.Fixed|mach.Overwrite, x.code, 0,
		mach.ProtRead|mach.ProtExec, mach.ProtRead|mach.ProtExec); err != nil {
		return
	}
	if _, err := mach.Map(s.stub.Task, x.tableVA, x.tableN, mach.Fixed|mach.Overwrite, x.table, 0,
		mach.ProtRead, mach.ProtRead); err != nil {
		return
	}
	s.xlMapped = true
}

// wantThunks reports whether code mapped for p's address space has its
// indirect branches go through the thunks (thunkFor): for a translated
// program's shared libraries and vDSO.
func (s *stubProc) wantThunks() bool { return s.xl != nil && !stubNoThunks }

// stubNoThunks leaves indirect branches as they are (BACON_STUB_NOTHUNKS=1,
// for diagnosis): returns and calls into a translated program then go
// through exceptions.
var stubNoThunks = os.Getenv("BACON_STUB_NOTHUNKS") != ""

// toNative and toGuest convert the PC on the way into and out of the stub.
func (s *stubProc) toNative(st *mach.ThreadState) {
	if s.xl != nil {
		if npc, ok := s.xl.im.ToNative(st.PC); ok {
			st.PC = npc
		}
	}
}

// A register the translation borrowed is given back from below SP
// (xlate.Image.Spilled), so that the state is the program's before the
// instruction.
func (s *stubProc) toGuest(c *a64.CPU, p *ipVP) {
	s.npc = c.PC
	if s.xl == nil {
		return
	}
	if r, ok := s.xl.im.Spilled(c.PC); ok {
		va := c.SP - -xlate.SpillOff
		if pa, _, ok := walkPA(p.bus.mem, p.bus.root, va); ok {
			c.X[r] = binary.LittleEndian.Uint64(p.bus.mem.Bytes(pa|va&(a64.PageSize-1), 8))
		}
	}
	if pc, _, ok := s.xl.im.ToGuest(c.PC); ok {
		c.PC = pc
	}
}

// midXlate reports whether pc is inside the translation of an instruction
// (a thread stopped there is let go on to the next; see settle).
func (s *stubProc) midXlate(pc uint64) bool {
	if s.xl == nil {
		return false
	}
	_, start, ok := s.xl.im.ToGuest(pc)
	return ok && !start
}

const aliasEnd = xlate.AliasBase + 1<<32

// inXlate reports whether blk is where translations go in the stub, so
// that guest memory there cannot be mapped.
func inXlate(blk uint64) bool {
	return blk >= xlate.AliasBase && blk < aliasEnd ||
		blk >= xlate.TableBase && blk < xlate.TableBase+1<<33 ||
		blk >= xlate.CodeVA && blk < xlate.CodeVA+1<<34
}

// handleXlate deals with what is particular to a translated program; done
// is false for the rest (with the PC converted already).
func (s *stubProc) handleXlate(v *VCPU, p *ipVP) (x *a64.Exception, done bool, err error) {
	c := &p.cpu
	if s.exc.Type != mach.ExcBadAccess {
		return nil, false, nil
	}
	addr := s.exc.Code[1]
	switch {
	case addr >= xlate.AliasBase && addr < aliasEnd:
		// Memory below 4 GB, through its alias.
		g := addr - xlate.AliasBase
		write := false
		if prot, ok := s.mapped[addr&^blockMask]; ok && prot&mach.ProtWrite == 0 {
			write = true
		}
		need := a64.PermRead
		if write {
			need = a64.PermWrite
		}
		if _, perm, ok := walkPA(p.bus.mem, p.bus.root, g); !ok || perm&need != need {
			fsc := uint32(a64.FSCTranslation)
			if ok {
				fsc = a64.FSCPermission
			}
			return &a64.Exception{Kind: a64.ExcDataAbort, Addr: g, Write: write, FSC: fsc}, true, nil
		}
		ok, fault := s.mapAlias(v, p, addr)
		switch {
		case ok:
			return nil, true, nil
		case fault != 0:
			return &a64.Exception{Kind: a64.ExcDataAbort, Addr: fault, FSC: a64.FSCTranslation}, true, nil
		}
		if stubTrace {
			fmt.Fprintf(os.Stderr, "stub %d: emulate at %#x (alias of %#x)\n", s.stub.PID, c.PC, g)
		}
		x, err := s.emulate(v, p, false) // the one instruction, as the program has it
		return x, true, err
	case s.xl.im.Opts.AllRegs && addr >= aliasEnd && addr < 1<<47 && s.xl.im.InCode(s.npc) &&
		!guestMapped(p, addr) && guestMapped(p, addr-xlate.AliasBase):
		// Memory between 4 GB and the alias (mapped there by the program
		// itself), which the translation took for memory below 4 GB.
		return s.emulateXlate(v, p)
	case s.xl.im.InCode(s.npc):
		// An indirect branch whose target has no translation: there as
		// it is (the vDSO, a signal trampoline).
		if rn, call, ok := s.xl.im.Dispatch(s.npc); ok {
			target := c.X[rn]
			if call {
				c.X[30] = c.PC + 4
			}
			c.PC = target
			return nil, true, nil
		}
		if addr >= 1<<47 {
			// Beyond any address: a register offset that held the pointer,
			// its base the alias of a small number; or a null pointer. As
			// the program has it.
			return s.emulateXlate(v, p)
		}
	case addr < 1<<32 && addr != s.npc && !s.xl.im.InCode(s.npc) && !s.xl.im.InText(s.npc) && s.patchAccess(p):
		// Code that runs as it is, at memory below 4 GB: again, through
		// the slot.
		return nil, true, nil
	case addr == s.npc && addr == xlate.SyscallVA && s.backToSVC(p):
		// A system call where the windows are not mapped (too many
		// VPs): the slow way.
		return &a64.Exception{Kind: a64.ExcSVC}, true, nil
	case addr == s.npc && s.xl.im.InText(addr):
		// Back to the program's code from code that runs as it is (a
		// return from the vDSO): the PC is converted when it goes on.
		return nil, true, nil
	}
	return nil, false, nil
}

func guestMapped(p *ipVP, va uint64) bool {
	_, _, ok := walkPA(p.bus.mem, p.bus.root, va)
	return ok
}

func (s *stubProc) emulateXlate(v *VCPU, p *ipVP) (*a64.Exception, bool, error) {
	if stubTrace {
		fmt.Fprintf(os.Stderr, "stub %d: emulate at %#x (fault at %#x)\n", s.stub.PID, p.cpu.PC, s.exc.Code[1])
	}
	x, err := s.emulate(v, p, false)
	return x, true, err
}

// mapAlias maps the alias of a block below 4 GB, if its pages are one
// block of RAM with one protection.
func (s *stubProc) mapAlias(v *VCPU, p *ipVP, addr uint64) (ok bool, fault uint64) {
	at := addr &^ blockMask
	g := at - xlate.AliasBase
	mem := p.bus.mem
	pa0 := ^uint64(0)
	var perm a64.Perm
	const n = blockSize / a64.PageSize
	var absent [n]bool
	var pas [n]uint64
	cov, _ := v.TLB.(covered)
	simple, readOnly := true, true
	for i := uint64(0); i < n; i++ {
		q := g + i*a64.PageSize
		d := walkDesc(mem, p.bus.root, q)
		if d == 0 {
			if cov == nil {
				return false, 0
			}
			if c, a := cov.Covered(q); c && a {
				return false, q
			}
			absent[i] = true
			continue
		}
		pm, ok := descPerm(d)
		if !ok {
			return false, 0
		}
		pm &^= a64.PermExec // never run from here
		pa := d & descOA
		pas[i] = pa
		if pm&a64.PermWrite != 0 || d&arm64.SwShared != 0 {
			readOnly = false
		}
		if pa0 == ^uint64(0) {
			pa0, perm = pa-i*a64.PageSize, pm
		} else if pm != perm || pa != pa0+i*a64.PageSize {
			simple = false
		}
	}
	if pa0 == ^uint64(0) {
		return false, 0
	}
	if simple && (pa0&blockMask != 0 || pa0 < mem.Base || pa0+blockSize > mem.Base+mem.Size) {
		simple = false
	}
	whole := true
	for i := range absent {
		if absent[i] {
			whole = false
			if simple && !mem.Reserved(pa0+uint64(i)*a64.PageSize) {
				simple = false
			}
		}
	}
	if !simple {
		if !readOnly {
			return false, 0
		}
		// Read-only pages that are not one block of RAM (the program's
		// .rodata and .eh_frame in a memory file system): a copy, as for
		// blocks of mixed pages (mapMixed). The unwinder of a C++ program
		// reads .eh_frame at every throw.
		off, ok := s.sm.shadow.getMixed(mem, pas, 0, nil)
		if !ok || s.mapShadow(at, off, mach.ProtRead) != nil {
			return false, 0
		}
		s.mapped[at] = mach.ProtRead
		delete(s.ramOf, at)
		return true, 0
	}
	prot := int32(mach.ProtRead)
	if perm&a64.PermWrite != 0 {
		prot |= mach.ProtWrite
	}
	if _, err := mach.Map(s.stub.Task, at, blockSize, mach.Fixed|mach.Overwrite, s.sm.ram, pa0-mem.Base,
		prot, mach.ProtRead|mach.ProtWrite); err != nil {
		return false, 0
	}
	s.mapped[at] = prot
	if whole {
		s.ramOf[at] = pa0
	} else {
		delete(s.ramOf, at)
	}
	return true, 0
}

// insnAt reads the program's instruction at pc: from the code it was
// translated from (its pages need not be there), or from guest memory.
func (s *stubProc) insnAt(p *ipVP, pc uint64) (uint32, bool) {
	if s.xl != nil && s.xl.im.InText(pc) {
		return binary.LittleEndian.Uint32(s.xl.im.Text[pc-s.xl.im.TextVA:]), true
	}
	return guestInsn(p, pc)
}

// Loads and stores of code that runs as it is (the shared libraries of a
// translated program, its dynamic linker) at addresses below 4 GB, where
// nothing can be mapped: the program's data, its strings, its GOT, which
// the libraries are given pointers to. The first such access of an
// instruction faults; the instruction then becomes, in the rewritten copy
// of its block, a branch to a slot in the window that makes the access at
// the alias (xlate.Access) and branches back. Other addresses go through
// the slot as they are (they have AliasBit set: xlateBrk, xlateHintMin).

// stubNoAccess leaves such accesses to be interpreted, one by one
// (BACON_STUB_NOACCESS=1, for diagnosis).
var stubNoAccess = os.Getenv("BACON_STUB_NOACCESS") != ""

// accessSlot returns the offset in the window of the slot for the access
// w at site (from the window), made on first use.
func (fw *fastWin) accessSlot(site int64, w uint32) (int64, bool) {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	if i, ok := fw.accesses[[2]int64{site, int64(w)}]; ok {
		return winSlots + int64(i)*16, true
	}
	code, spilled, ok := xlate.Access(w)
	if !ok || len(code)+1 > 8 {
		return 0, false
	}
	i := uint32(len(fw.sites))
	off := winSlots + int64(i)*16
	if off+32 > winSize {
		return 0, false
	}
	back := off + 4*int64(len(code))
	code = append(code, arm64.B(int32(site+4-back)))
	b := fw.mem[off : off+32]
	for k, w := range code {
		binary.LittleEndian.PutUint32(b[4*k:], w)
	}
	localICache(b)
	if fw.accesses == nil {
		fw.accesses, fw.accessAt = map[[2]int64]uint32{}, map[uint32]accessSlot{}
	}
	fw.accesses[[2]int64{site, int64(w)}] = i
	fw.accessAt[i] = accessSlot{site: site, spilled: spilled}
	fw.sites = append(fw.sites, noSite, noSite)
	return off, true
}

// accessOf returns the slot of accessSlot that off (from the window) is in.
func (fw *fastWin) accessOf(off int64) (at int64, a accessSlot, ok bool) {
	if off < winSlots {
		return 0, accessSlot{}, false
	}
	i := uint32((off - winSlots) / 16)
	fw.mu.Lock()
	defer fw.mu.Unlock()
	if a, ok = fw.accessAt[i]; !ok {
		if a, ok = fw.accessAt[i-1]; !ok || i == 0 {
			return 0, accessSlot{}, false
		}
		i--
	}
	return winSlots + int64(i)*16, a, true
}

// patchAccess makes the load or store at the PC, in code that runs as it
// is, which faulted below 4 GB, go through its slot from now on.
func (s *stubProc) patchAccess(p *ipVP) bool {
	if stubNoAccess {
		return false
	}
	c := &p.cpu
	pc := c.PC
	fail := func(why string) bool {
		if stubTrace {
			fmt.Fprintf(os.Stderr, "stub %d: access at %#x (%#x) not through a slot: %s\n", s.stub.PID, pc, s.exc.Code[1], why)
		}
		return false
	}
	blk := pc &^ blockMask
	off, ok := s.copyAt[blk]
	if !ok || s.mapped[blk]&protExec == 0 || !s.winsMapped {
		return fail("not a rewritten copy")
	}
	w, ok := guestInsn(p, pc)
	if !ok {
		return fail("no instruction")
	}
	win, ok := window(s.wins, pc)
	if !ok {
		return fail("out of reach")
	}
	site := int64(pc - win)
	slot, ok := s.sm.fast.accessSlot(site, w)
	if !ok {
		return fail(fmt.Sprintf("no slot for %08x", w))
	}
	sc := &s.sm.shadow
	sc.mu.Lock()
	defer sc.mu.Unlock()
	at := sc.mem[off+pc&blockMask:][:4]
	if binary.LittleEndian.Uint32(at) != w {
		return fail("the copy differs")
	}
	binary.LittleEndian.PutUint32(at, arm64.B(int32(slot-site)))
	localICache(at)
	if stubTrace {
		fmt.Fprintf(os.Stderr, "stub %d: access at %#x (%#x) through its slot: %08x\n", s.stub.PID, pc, s.exc.Code[1], w)
	}
	return true
}

// handleAccess deals with an exception of the thread in the slot of an
// access (accessSlot); false if it is not in one.
func (s *stubProc) handleAccess(v *VCPU, p *ipVP) (*a64.Exception, bool, error) {
	c := &p.cpu
	var win uint64
	for _, w := range s.wins {
		if w != 0 && c.PC >= w+winSlots && c.PC < w+winSize {
			win = w
		}
	}
	if win == 0 || s.exc.Type != mach.ExcBadAccess {
		return nil, false, nil
	}
	at, a, ok := s.sm.fast.accessOf(int64(c.PC - win))
	if !ok {
		return nil, false, nil
	}
	addr := s.exc.Code[1]
	k := (int64(c.PC-win) - at) / 4 // the instruction of the slot
	restore := func() {
		if a.spilled >= 0 && k > 0 {
			va := c.SP - -xlate.SpillOff
			if pa, _, ok := walkPA(p.bus.mem, p.bus.root, va); ok {
				c.X[a.spilled] = binary.LittleEndian.Uint64(p.bus.mem.Bytes(pa|va&(a64.PageSize-1), 8))
			}
		}
		c.PC = win + uint64(a.site)
		s.npc = c.PC
	}
	if addr < 1<<32 && k > 0 {
		// Not through the alias after all (a base with AliasBit set, and
		// an offset below it): the instruction as the program has it.
		restore()
		x, err := s.emulate(v, p, false)
		return x, true, err
	}
	if addr < xlate.AliasBase || addr >= aliasEnd {
		// The access itself, above 4 GB, or the stack where the register
		// is kept (the first store, before anything is changed): as a fault
		// of the instruction.
		restore()
		x, err := s.handleExc(v, p, stubExc{kind: excFault, addr: addr})
		return x, true, err
	}
	// The access itself: as the instruction's, at the address below 4 GB.
	restore()
	x, _, err := s.handleXlate(v, p)
	return x, true, err
}
