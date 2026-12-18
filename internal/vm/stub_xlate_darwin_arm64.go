package vm

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"unsafe"

	"github.com/shibukawa/bacon/internal/a64"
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
// at textVA, for the stub backend; nil if the machine is not one. The
// result goes to the address space (mm.AddressSpace.SetNative).
func (m *Machine) Translate(textVA uint64, text []byte) (any, error) {
	if m.st == nil || stubNoXlate {
		return nil, nil
	}
	return m.st.translate(textVA, text)
}

// stubNoXlate interprets programs at low addresses instead
// (BACON_STUB_NOXLATE=1), for diagnosis.
var stubNoXlate = os.Getenv("BACON_STUB_NOXLATE") != ""

func (sm *stubMachine) translate(textVA uint64, text []byte) (*stubXlate, error) {
	h := sha256.New()
	binary.Write(h, binary.LittleEndian, textVA)
	h.Write(text)
	var key [32]byte
	h.Sum(key[:0])
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if x, ok := sm.xlates[key]; ok {
		return x, nil
	}
	im, err := xlate.Translate(text, textVA)
	if err != nil {
		return nil, err
	}
	x := &stubXlate{im: im}
	code := make([]byte, 4*len(im.Code))
	for i, w := range im.Code {
		binary.LittleEndian.PutUint32(code[4*i:], w)
	}
	if x.code, x.codeLen, err = entryWith(code, 0); err != nil {
		return nil, err
	}
	at := xlate.TableBase + 2*textVA
	x.tableVA = at &^ blockMask
	if x.table, x.tableN, err = entryWith(im.Table(), at-x.tableVA); err != nil {
		mach.Deallocate(x.code)
		return nil, err
	}
	if sm.xlates == nil {
		sm.xlates = map[[32]byte]*stubXlate{}
	}
	sm.xlates[key] = x
	return x, nil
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

// toNative and toGuest convert the PC on the way into and out of the stub.
func (s *stubProc) toNative(st *mach.ThreadState) {
	if s.xl != nil {
		if npc, ok := s.xl.im.ToNative(st.PC); ok {
			st.PC = npc
		}
	}
}

func (s *stubProc) toGuest(c *a64.CPU) {
	s.npc = c.PC
	if s.xl != nil {
		if pc, _, ok := s.xl.im.ToGuest(c.PC); ok {
			c.PC = pc
		}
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
	case addr == s.npc && s.xl.im.InText(addr):
		// Back to the program's code from code that runs as it is (a
		// return from the vDSO): the PC is converted when it goes on.
		return nil, true, nil
	}
	return nil, false, nil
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
	cov, _ := v.TLB.(covered)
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
		if pa0 == ^uint64(0) {
			pa0, perm = pa-i*a64.PageSize, pm
		} else if pm != perm || pa != pa0+i*a64.PageSize {
			return false, 0
		}
	}
	if pa0 == ^uint64(0) || pa0&blockMask != 0 || pa0 < mem.Base || pa0+blockSize > mem.Base+mem.Size {
		return false, 0
	}
	whole := true
	for i := range absent {
		if absent[i] {
			whole = false
			if !mem.Reserved(pa0 + uint64(i)*a64.PageSize) {
				return false, 0
			}
		}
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
