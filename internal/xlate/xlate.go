// Package xlate translates the code of AArch64 programs that are fixed at
// low addresses (Go's static executables at 0x10000, say) into code that
// the stub backend can run natively on a Mac, where nothing can be mapped
// below 4 GB (internal/vm/stub_darwin_arm64.go).
//
// The program keeps its addresses: registers, the stack and memory hold
// the same values as when it runs as it is, return addresses and all, so
// that Go's runtime, which reads its own PCs, sees nothing new. Only the
// code moves, to CodeVA, and only memory accesses change:
//
//   - A load or store whose base register points below 4 GB goes to the
//     alias of that memory, AliasBase above it, which the stub maps. The
//     base is computed into x18, which Go never uses, without branches or
//     flags (adjust); the stack and the heap, above 4 GB, are used as they
//     are.
//   - A direct branch goes to the translation of its target. A call puts
//     the program's return address in x30 itself.
//   - An indirect branch (BR, BLR, RET) looks the translation of its
//     target up in a table, TableBase + 2*target, but for a target with
//     NativeBit set, code that runs as it is (shared libraries, the vDSO):
//     it branches there itself. Another target without a translation
//     faults at the table; the stub then branches to it as it is.
//   - PC-relative addresses (ADR, ADRP, literal loads) become constants.
//   - svc #0 and writes of TPIDR_EL0 become breakpoints, reads of
//     TPIDR_EL0 read TPIDRRO_EL0, as for code that runs as it is.
//
// Code that uses x18 as well (C, C++, Rust: Options.AllRegs) borrows a
// register instead: one that the instruction overwrites anyway (the
// destination of a load), or else one that it saves just below SP, where
// nothing lives on Linux (there is no red zone: signal frames go there),
// and loads back after. An indirect branch borrows x17 so, and goes
// through a pad per target that loads it back. A thread stopped by an
// exception with a register borrowed has it back first (Image.Spilled).
// A program of both (Go's, with cgo) has its Go functions translated as
// Go's (Options.Go).
//
// Each instruction becomes a short sequence; an exception in one comes
// from an instruction that changes nothing the program sees before it
// (so it maps back to the original instruction), and a thread stopped
// elsewhere in one is let go on to the next (Image.ToGuest).
package xlate

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
)

// Where things are in the stub.
const (
	AliasBit  = 46
	AliasBase = 1 << AliasBit    // + address, for addresses below 4 GB
	NativeBit = 46               // set in the addresses of code that runs as it is
	TableBase = 0x3000_0000_0000 // + 2*address: the translation (8 bytes)
	CodeVA    = 0x3800_0000_0000 // the translated code
	SyscallVA = CodeVA - 4<<20   // the stub's code for system calls (Options.FastSVC)

	// SyscallFrame is how far below SP a system call's frame starts. It
	// is 48 bytes long, and leaves alone what is just below SP, which Go
	// uses: its frame pointer at -8, and runtime.clone's child its
	// arguments, across a system call, as Linux leaves them.
	SyscallFrame = 128
	BrkSVC       = 0xB5C   // what svc #0 and MSR TPIDR_EL0 become
	lowLimit     = 1 << 32 // addresses below are aliased
	maxText      = 1 << 30 // text that can be translated

	// SpillOff is where a borrowed register is kept, from SP (AllRegs).
	SpillOff = -16
	// maxCode is how long the translation can be: its direct branches, and
	// its calls of SyscallVA, must reach (128 MB).
	maxCode = 128<<20 - (CodeVA - SyscallVA)
	// padWords is the length of a pad (AllRegs): the load of x17 and the
	// branch to the translation.
	padWords = 2
)

// Version changes with what Translate makes (for caches of translations).
const Version = 7

// Options say how to translate.
type Options struct {
	// FastSVC calls the stub's code at SyscallVA for svc #0, with x16 and
	// x30 saved below SP, as the stub backend's slots do; else svc #0
	// becomes a breakpoint.
	FastSVC bool
	// AllRegs is for code that may use every register, x18 included (all
	// but Go's): registers are borrowed and given back (see above).
	AllRegs bool
	// Go, with AllRegs, are ranges [start, end) of the text that are Go's
	// code all the same, translated as without AllRegs.
	Go [][2]uint64
}

// Image is the translation of the code of a program.
type Image struct {
	TextVA uint64   // the program's code...
	Text   []byte   // ... and its bytes
	Code   []uint32 // at CodeVA; with AllRegs, the pads after the translations
	Starts []uint32 // per instruction of Text: where its translation starts in Code
	Opts   Options
	// Direct has a bit per instruction (AllRegs): the table leads straight
	// to its translation, which does not read x17, rather than to its pad.
	Direct []uint32

	live  []uint32 // per instruction: the registers live after it (AllRegs, Translate; nil if not known)
	short []bool   // per instruction: a conditional branch to the translation (Translate)
	goIns []uint64 // a bit per instruction in Opts.Go
}

// all reports whether instruction i is translated with AllRegs.
func (im *Image) all(i int) bool {
	return im.Opts.AllRegs && (im.goIns == nil || im.goIns[i/64]&(1<<(i%64)) == 0)
}

// setGo marks the instructions of Opts.Go.
func (im *Image) setGo() {
	if !im.Opts.AllRegs || len(im.Opts.Go) == 0 {
		return
	}
	n := len(im.Text) / 4
	im.goIns = make([]uint64, (n+63)/64)
	for _, r := range im.Opts.Go {
		lo, hi := max(r[0], im.TextVA), min(r[1], im.TextVA+uint64(len(im.Text)))
		for va := (lo + 3) &^ 3; va < hi; va += 4 {
			i := (va - im.TextVA) / 4
			im.goIns[i/64] |= 1 << (i % 64)
		}
	}
}

// pads is where the pads start in Code (AllRegs): padWords per instruction.
func (im *Image) pads() uint32 { return im.Starts[len(im.Starts)-1] }

// Translate translates text, which is at textVA.
func Translate(text []byte, textVA uint64, opts Options) (*Image, error) {
	if len(text)%4 != 0 || textVA%4 != 0 || textVA+uint64(len(text)) > lowLimit || len(text) > maxText {
		return nil, errors.New("xlate: text not translatable")
	}
	im := &Image{TextVA: textVA, Text: text, Starts: make([]uint32, len(text)/4+1), Opts: opts}
	im.setGo()
	n := len(text) / 4
	if opts.AllRegs {
		var liveIn []uint32
		im.live, liveIn = liveness(text)
		im.Direct = make([]uint32, (n+31)/32)
		for i := range liveIn {
			if liveIn[i]&(1<<17) == 0 || !im.all(i) {
				im.Direct[i/32] |= 1 << (i % 32)
			}
		}
	}
	sizes := func() uint32 {
		var size uint32
		for i := 0; i < n; i++ {
			im.Starts[i] = size
			size += uint32(len(im.one(i, nil)))
		}
		im.Starts[n] = size
		return size
	}
	sizes()
	// Conditional branches that reach their targets' translations branch
	// there themselves; the translation only gets shorter for it, so they
	// still do.
	im.short = make([]bool, n)
	for i := 0; i < n; i++ {
		w := binary.LittleEndian.Uint32(text[4*i:])
		if target, bits, ok := condTarget(w, textVA+4*uint64(i)); ok && im.InText(target) {
			d := int64(im.Starts[(target-textVA)/4]) - int64(im.Starts[i])
			im.short[i] = d >= -(1<<(bits-1)) && d < 1<<(bits-1)
		}
	}
	size := sizes()
	total := uint64(size)
	if opts.AllRegs {
		total += padWords * uint64(n)
	}
	if 4*total > maxCode {
		return nil, fmt.Errorf("xlate: translation too long (%d MB)", 4*total>>20)
	}
	im.Code = make([]uint32, 0, total)
	for i := 0; i < n; i++ {
		im.Code = im.one(i, im.Code)
	}
	if uint32(len(im.Code)) != size {
		return nil, fmt.Errorf("xlate: %d words, %d planned", len(im.Code), size)
	}
	if opts.AllRegs {
		for i := 0; i < n; i++ {
			im.Code = append(im.Code, unspill(17))
			from, to := len(im.Code), int(im.Starts[i])
			im.Code = append(im.Code, 0x14000000|uint32(to-from)&0x03FFFFFF) // b
		}
	}
	return im, nil
}

// Load makes the Image that Translate made of text, from its Code, Starts
// and Direct (kept in a cache), after checking that they fit.
func Load(text []byte, textVA uint64, opts Options, code, starts, direct []uint32) (*Image, error) {
	n := len(text) / 4
	pads, nd := uint64(0), 0
	if opts.AllRegs {
		pads, nd = padWords*uint64(n), (n+31)/32
	}
	if len(starts) != n+1 || uint64(starts[n])+pads != uint64(len(code)) || len(direct) != nd {
		return nil, errors.New("xlate: translation does not fit the code")
	}
	for i := range n {
		if starts[i] > starts[i+1] {
			return nil, errors.New("xlate: translation out of order")
		}
	}
	if !opts.AllRegs {
		direct = nil
	}
	im := &Image{TextVA: textVA, Text: text, Code: code, Starts: starts, Opts: opts, Direct: direct}
	im.setGo()
	return im, nil
}

// Table returns the table of translations, for TableBase + 2*TextVA on.
// With AllRegs, it leads to the pads, which load x17 back, but for
// instructions that do not need it (Direct).
func (im *Image) Table() []byte {
	b := make([]byte, 8*(len(im.Starts)-1))
	for i := range len(im.Starts) - 1 {
		at := uint64(im.Starts[i])
		if im.Opts.AllRegs && im.Direct[i/32]&(1<<(i%32)) == 0 {
			at = uint64(im.pads()) + padWords*uint64(i)
		}
		binary.LittleEndian.PutUint64(b[8*i:], CodeVA+4*at)
	}
	return b
}

// InText reports whether pc is in the program's code.
func (im *Image) InText(pc uint64) bool {
	return pc >= im.TextVA && pc < im.TextVA+uint64(len(im.Text)) && pc%4 == 0
}

// ToNative returns the translation of the instruction at pc.
func (im *Image) ToNative(pc uint64) (uint64, bool) {
	if !im.InText(pc) {
		return 0, false
	}
	return CodeVA + 4*uint64(im.Starts[(pc-im.TextVA)/4]), true
}

// InCode reports whether npc is in the translated code.
func (im *Image) InCode(npc uint64) bool {
	return npc >= CodeVA && npc < CodeVA+4*uint64(len(im.Code))
}

// ToGuest returns the instruction whose translation npc is in, and whether
// npc is where that translation starts.
func (im *Image) ToGuest(npc uint64) (pc uint64, start, ok bool) {
	if !im.InCode(npc) || npc%4 != 0 {
		return 0, false, false
	}
	w := uint32((npc - CodeVA) / 4)
	if w >= im.pads() { // a pad: on its way to the translation
		return im.TextVA + 4*uint64((w-im.pads())/padWords), false, true
	}
	i := sort.Search(len(im.Starts), func(i int) bool { return im.Starts[i] > w }) - 1
	if i < 0 || i >= len(im.Starts)-1 {
		return 0, false, false
	}
	return im.TextVA + 4*uint64(i), im.Starts[i] == w, true
}

// Dispatch reports whether npc is the load from the table of an indirect
// branch, and which register holds the target and whether it is a call.
func (im *Image) Dispatch(npc uint64) (rn int, call bool, ok bool) {
	pc, _, ok := im.ToGuest(npc)
	if !ok {
		return 0, false, false
	}
	w := binary.LittleEndian.Uint32(im.Text[pc-im.TextVA:])
	k, rn, call := branchReg(w)
	if !k {
		return 0, false, false
	}
	// The load from the table: the translation's only ldr xs, [xs].
	if ld := im.Code[(npc-CodeVA)/4]; ld&^(31<<5|31) != ldrImm(0, 0) || ld&31 != ld>>5&31 {
		return 0, false, false
	}
	return rn, call, true
}

// Spilled reports which register the translation has borrowed at npc,
// kept at SP+SpillOff (AllRegs). A thread stopped there by an exception
// has it back from there first: then the program's state is the one
// before the instruction.
func (im *Image) Spilled(npc uint64) (r int, ok bool) {
	if !im.Opts.AllRegs || !im.InCode(npc) || npc%4 != 0 {
		return 0, false
	}
	if w := uint32((npc - CodeVA) / 4); w >= im.pads() {
		return 17, (w-im.pads())%padWords == 0 // before the pad's load
	}
	pc, start, ok := im.ToGuest(npc)
	if !ok || start || !im.all(int(pc-im.TextVA)/4) {
		return 0, false
	}
	first := im.Code[im.Starts[(pc-im.TextVA)/4]]
	if first&^31 != spill(0) {
		return 0, false
	}
	return int(first & 31), true
}

// Access returns code for code that runs as it is (a shared library of a
// translated program) to make the load or store w at an address below 4 GB:
// w with its base register's address aliased, as with AllRegs, which
// leaves addresses with AliasBit set alone. It borrows a register, kept at
// SP+SpillOff until the code ends (spilled), not the load's destination as
// the translation does: with that, code in the shared libraries (cc1's,
// glibc's) went wrong now and then, which was not tracked down. ok is false
// for anything else, and for w based on SP.
func Access(w uint32) (code []uint32, spilled int, ok bool) {
	if w&0xFFFFFFE0 == 0xD50B7420 { // dc zva (memset)
		s := scratch(w)
		code = aliasOf([]uint32{spill(s)}, int(w&31), s)
		return append(code, 0xD50B7420|uint32(s), unspill(s)), s, true
	}
	rn, wb, ok := loadStore(w)
	if !ok || rn == 31 {
		return nil, 0, false
	}
	// A register offset may be what holds the address (x0 + x5, x5 the
	// difference of two pointers): the address is made whole first.
	orig := w
	addr := func(out []uint32, s int) []uint32 { return aliasOf(out, rn, s) }
	if add, plain, ok := regOffset(w); ok {
		w = plain
		addr = func(out []uint32, s int) []uint32 {
			return aliasOf(append(out, add|uint32(s)), s, s)
		}
	}
	s := scratch(orig)
	code = append(addr([]uint32{spill(s)}, s), w&^(31<<5)|uint32(s)<<5)
	code = writeback(code, w, rn, wb)
	return append(code, unspill(s)), s, true
}

// regOffset reports whether w is a load or store of one register at a
// register offset, [xn, xm, extend #amount]: add makes that address (but
// for its destination, to be set), and plain is w at [its base].
func regOffset(w uint32) (add, plain uint32, ok bool) {
	if w&0x3B200C00 != 0x38200800 {
		return 0, 0, false
	}
	size := w >> 30
	if w>>26&1 == 1 { // SIMD and FP: Q in opc's high bit
		size |= w >> 23 & 1 << 2
	}
	amount := uint32(0)
	if w>>12&1 == 1 {
		amount = size
	}
	rm, option, rn := w>>16&31, w>>13&7, w>>5&31
	add = 0x8B200000 | rm<<16 | option<<13 | amount<<10 | rn<<5 // add xd, xn, rm, extend #amount
	plain = w&^(1<<21|0x1F<<16|0x3F<<10) | 1<<24
	return add, plain, true
}

func branchReg(w uint32) (ok bool, rn int, call bool) {
	switch w & 0xFFFFFC1F {
	case 0xD61F0000, 0xD65F0000: // BR, RET
		return true, int(w >> 5 & 31), false
	case 0xD63F0000: // BLR
		return true, int(w >> 5 & 31), true
	}
	return false, 0, false
}

// one translates instruction i, appended to out.
func (im *Image) one(i int, out []uint32) []uint32 {
	w := binary.LittleEndian.Uint32(im.Text[4*i:])
	pc := im.TextVA + 4*uint64(i)
	if im.all(i) {
		if out, ok := im.oneAll(out, i, w, pc); ok {
			return out
		}
	}
	if im.short != nil && im.short[i] {
		target, bits, _ := condTarget(w, pc)
		from, to := int(im.Starts[i]), int(im.Starts[(target-im.TextVA)/4])
		mask := uint32(1)<<bits - 1
		return append(out, w&^(mask<<5)|uint32(to-from)&mask<<5)
	}
	switch {
	case w&0xFC000000 == 0x14000000: // B
		return im.jump(out, pc, pc+uint64(sext(w, 26)<<2), false)
	case w&0xFC000000 == 0x94000000: // BL
		return im.jump(out, pc, pc+uint64(sext(w, 26)<<2), true)
	case w&0xFF000000 == 0x54000000: // B.cond, BC.cond (bit 4: a hint)
		cond := w & 15
		target := pc + uint64(sext(w>>5, 19)<<2)
		if cond >= 14 {
			return im.jump(out, pc, target, false)
		}
		return im.cond(out, pc, target, 0x54000000|cond^1)
	case w&0x7E000000 == 0x34000000: // CBZ, CBNZ
		target := pc + uint64(sext(w>>5, 19)<<2)
		return im.cond(out, pc, target, w&^0x00FFFFE0^1<<24)
	case w&0x7E000000 == 0x36000000: // TBZ, TBNZ
		target := pc + uint64(sext(w>>5, 14)<<2)
		return im.cond(out, pc, target, w&^0x0007FFE0^1<<24)
	}
	if ok, rn, call := branchReg(w); ok {
		// x18 = table entry of the target; then the call's return address.
		lookup := []uint32{addReg(18, rn, rn), orrImm(18, 18, TableBase), ldrImm(18, 18)}
		if call {
			lookup = movConst(lookup, 30, pc+4)
		}
		lookup = append(lookup, 0xD61F0000|18<<5) // br x18
		return native(out, lookup, w, pc, rn, 18, call)
	}
	switch {
	case w&0x9F000000 == 0x10000000: // ADR
		imm := sext(w>>29&3|w>>3&0x1FFFFC, 21)
		return movConst(out, int(w&31), pc+uint64(imm))
	case w&0x9F000000 == 0x90000000: // ADRP
		imm := sext(w>>29&3|w>>3&0x1FFFFC, 21)
		return movConst(out, int(w&31), pc&^0xFFF+uint64(imm<<12))
	case w&0x3B000000 == 0x18000000: // load literal
		addr := pc + uint64(sext(w>>5, 19)<<2)
		ld, ok := literalAsOffset(w)
		if !ok {
			return append(out, nop) // PRFM
		}
		out = movConst(out, 18, addr)
		if addr < lowLimit {
			out = append(out, movk(18, AliasBase>>32, 32))
		}
		return append(out, ld)
	case isSVC(w) && im.Opts.FastSVC: // svc: the stub's code
		out = append(out, stpPre(16, 30, 31, -SyscallFrame))
		from := CodeVA + 4*uint64(len(out))
		return append(out, 0x94000000|uint32(int64(SyscallVA-from)>>2)&0x03FFFFFF, ldpPost(16, 30, 31, SyscallFrame))
	case isSVC(w), w&^31 == 0xD51BD040: // svc, msr tpidr_el0
		return append(out, 0xD4200000|BrkSVC<<5)
	case w&^31 == 0xD53BD040: // mrs tpidr_el0 -> tpidrro_el0
		return append(out, 0xD53BD060|w&31)
	case w&0xFFFFFFE0 == 0xD50B7420: // dc zva
		rt := int(w & 31)
		out = adjust(out, rt, 18)
		return append(out, 0xD50B7420|18)
	}
	if rn, wb, ok := loadStore(w); ok && rn != 31 {
		out = adjust(out, rn, 18)
		out = append(out, w&^(31<<5)|18<<5)
		return writeback(out, w, rn, wb)
	}
	return append(out, w)
}

// jump branches to the translation of target, or to target itself if it
// has none; call puts the return address in x30 first.
func (im *Image) jump(out []uint32, pc, target uint64, call bool) []uint32 {
	if im.all(int(pc-im.TextVA)/4) && !im.InText(target) {
		// No register to spare: the stub interprets the branch.
		return append(out, 0xD4200000|BrkSVC<<5)
	}
	if call {
		out = movConst(out, 30, pc+4)
	}
	if im.InText(target) {
		// In pass two, out is all the code so far; in pass one only the
		// length counts.
		from := CodeVA + 4*uint64(len(out))
		to := CodeVA + 4*uint64(im.Starts[(target-im.TextVA)/4])
		return append(out, 0x14000000|uint32(int64(to-from)>>2)&0x03FFFFFF)
	}
	out = movConst(out, 18, target)
	return append(out, 0xD61F0000|18<<5)
}

// native appends the translation of the indirect branch w at pc, to xrn:
// lookup, the way through the table, unless the target has NativeBit set.
// Code there runs as it is: the branch goes there itself, a call with the
// program's return address in x30 (s holds the target of BLR x30).
func native(out, lookup []uint32, w uint32, pc uint64, rn, s int, call bool) []uint32 {
	var nat []uint32
	switch {
	case call && rn == 30:
		nat = append(nat, orrReg(s, 30))
		nat = movConst(nat, 30, pc+4)
		nat = append(nat, 0xD61F0000|uint32(s)<<5) // br xs
	case call:
		nat = movConst(nat, 30, pc+4)
		nat = append(nat, 0xD61F0000|uint32(rn)<<5) // br xn
	default:
		nat = append(nat, w) // ret xn, br xn
	}
	out = append(out, tbnz(rn, NativeBit, len(lookup)+1))
	return append(append(out, lookup...), nat...)
}

// tbnz tests bit (32 or more) of xt, and branches words ahead if it is set.
func tbnz(t, bit, words int) uint32 {
	return 0xB7000000 | uint32(bit-32)<<19 | uint32(words)&0x3FFF<<5 | uint32(t)
}

func orrReg(d, m int) uint32 { return 0xAA0003E0 | uint32(m)<<16 | uint32(d) } // mov xd, xm

// condTarget reports whether w is a conditional branch, and its target
// and how many bits its offset has (at bit 5).
func condTarget(w uint32, pc uint64) (target uint64, bits uint, ok bool) {
	switch {
	case w&0xFF000000 == 0x54000000 && w&15 < 14: // B.cond, BC.cond
		return pc + uint64(sext(w>>5, 19)<<2), 19, true
	case w&0x7E000000 == 0x34000000: // CBZ, CBNZ
		return pc + uint64(sext(w>>5, 19)<<2), 19, true
	case w&0x7E000000 == 0x36000000: // TBZ, TBNZ
		return pc + uint64(sext(w>>5, 14)<<2), 14, true
	}
	return 0, 0, false
}

// cond translates a conditional branch: inv, the opposite condition, skips
// the branch to target.
func (im *Image) cond(out []uint32, pc, target uint64, inv uint32) []uint32 {
	skip := uint32(len(im.jump(nil, pc, target, false)) + 1) // in words
	out = append(out, inv|skip<<5)
	return im.jump(out, pc, target, false)
}

// oneAll translates what borrows a register with AllRegs; ok is false for
// the rest, translated as for Go.
func (im *Image) oneAll(out []uint32, i int, w uint32, pc uint64) (_ []uint32, ok bool) {
	if ok, rn, call := branchReg(w); ok {
		// s = table entry of the target, which leads to a pad that loads
		// x17 back; then the call's return address. A call or a return
		// need not keep x16 or x17 (AAPCS64: veneers and PLTs change them),
		// other branches (jump tables) keep x17 below SP.
		s := 17
		br := w&0xFFFFFC1F == 0xD61F0000
		if !br { // BLR, RET
			if rn == 17 {
				s = 16 // keep the target for Dispatch
			}
		} else {
			out = append(out, spill(17))
		}
		lookup := []uint32{addReg(s, rn, rn), orrImm(s, s, TableBase), ldrImm(s, s)}
		if call {
			lookup = movConst(lookup, 30, pc+4)
		}
		lookup = append(lookup, 0xD61F0000|uint32(s)<<5) // br xs
		if br {
			// To native code with x17 loaded back.
			out = append(out, tbnz(rn, NativeBit, len(lookup)+1))
			return append(append(out, lookup...), unspill(17), w), true
		}
		return native(out, lookup, w, pc, rn, s, call), true
	}
	switch {
	case w&0x3B000000 == 0x18000000: // load literal
		addr := pc + uint64(sext(w>>5, 19)<<2)
		ld, ok := literalAsOffset(w)
		if !ok {
			return append(out, nop), true // PRFM
		}
		s, rt := 17, int(w&31)
		gpr := w>>26&1 == 0 && rt != 31
		if gpr {
			s = rt // the destination
		} else {
			out = append(out, spill(s))
		}
		out = movConst(out, s, addr)
		if addr < lowLimit {
			out = append(out, movk(s, AliasBase>>32, 32))
		}
		out = append(out, ld&^(31<<5)|uint32(s)<<5)
		if !gpr {
			out = append(out, unspill(s))
		}
		return out, true
	case w&0xFFFFFFE0 == 0xD50B7420: // dc zva
		rt := int(w & 31)
		s := scratch(w)
		out = append(out, spill(s))
		out = aliasOf(out, rt, s)
		return append(out, 0xD50B7420|uint32(s), unspill(s)), true
	}
	rn, wb, ok := loadStore(w)
	if !ok || rn == 31 {
		return out, false
	}
	// At a register offset, the address is made whole first: the base
	// may be the small one (an index, with a pointer at the offset).
	orig := w
	addr := func(out []uint32, s int) []uint32 { return aliasOf(out, rn, s) }
	rm := -1
	if add, plain, ok := regOffset(w); ok {
		w, rm = plain, int(w>>16&31)
		addr = func(out []uint32, s int) []uint32 {
			return aliasOf(append(out, add|uint32(s)), s, s)
		}
	}
	if d, plain, ok := loadInto(w); ok && d != rm {
		// The load's destination holds the address until the load.
		out = addr(out, d)
		out = append(out, plain&^(31<<5)|uint32(d)<<5)
		return writeback(out, w, rn, wb), true
	}
	if d, ok := im.dead(i, orig); ok {
		// A register that the code after overwrites before it reads it.
		out = addr(out, d)
		out = append(out, w&^(31<<5)|uint32(d)<<5)
		return writeback(out, w, rn, wb), true
	}
	s := scratch(orig)
	out = append(out, spill(s))
	out = addr(out, s)
	out = append(out, w&^(31<<5)|uint32(s)<<5) // a writeback here changes s alone
	out = writeback(out, w, rn, wb)
	return append(out, unspill(s)), true
}

// dead finds a register that instruction i (w) does not use and that is
// not live after it: on every way on, the code overwrites it before it
// reads it, so what it holds after i does not matter.
func (im *Image) dead(i int, w uint32) (int, bool) {
	if im.live == nil {
		return 0, false
	}
	d := allRegs &^ im.live[i] &^ fields(w)
	for r := 30; r >= 0; r-- {
		if d&(1<<r) != 0 {
			return r, true
		}
	}
	return 0, false
}

const allRegs = uint32(1)<<31 - 1 // x0..x30

// maxPasses bounds liveness; nil if it has not settled by then.
const maxPasses = 100

// liveness finds the registers live after each instruction of text,
// with what regUse knows of each instruction, over the branches
// between them. A branch whose target is not known (by register, out of
// the text, svc) may need any register after it; a call (BL, BLR) or a
// return any but x16 and x17, which a veneer or a PLT may change on the
// way (AAPCS64): neither callees nor callers expect anything in them.
func liveness(text []byte) (liveOut, liveIn []uint32) {
	n := len(text) / 4
	type insn struct {
		reads, writes, extra uint32
		succ                 [2]int32 // -1: none
	}
	in := make([]insn, n)
	for i := range n {
		w := binary.LittleEndian.Uint32(text[4*i:])
		x := &in[i]
		x.succ = [2]int32{int32(i + 1), -1}
		if i+1 == n {
			x.succ[0], x.extra = -1, allRegs
		}
		to := func(off int64) int32 {
			if t := int64(i) + off; t >= 0 && t < int64(n) {
				return int32(t)
			}
			x.extra = allRegs
			return -1
		}
		switch {
		case w&0x7C000000 == 0x14000000: // B, BL
			if w>>31 == 1 {
				x.succ[0], x.extra = -1, allRegs&^(1<<16|1<<17)
			} else {
				x.succ[0] = to(sext(w, 26))
			}
		case w&0xFF000000 == 0x54000000: // B.cond
			x.succ[1] = to(sext(w>>5, 19))
		case w&0x7E000000 == 0x34000000: // CBZ, CBNZ
			x.reads = 1 << (w & 31) & allRegs
			x.succ[1] = to(sext(w>>5, 19))
		case w&0x7E000000 == 0x36000000: // TBZ, TBNZ
			x.reads = 1 << (w & 31) & allRegs
			x.succ[1] = to(sext(w>>5, 14))
		case w&0xFFFFFC1F == 0xD63F0000, w&0xFFFFFC1F == 0xD65F0000: // BLR, RET
			x.reads = 1 << (w >> 5 & 31) & allRegs
			x.succ[0], x.extra = -1, allRegs&^(1<<16|1<<17)
		case w&0xFE000000 == 0xD6000000, w&0xFF000000 == 0xD4000000: // BR and others; svc, brk
			x.succ[0], x.extra = -1, allRegs
		case w&0xFFFFF01F == 0xD503201F: // hints
			if crm, op2 := w>>8&15, w>>5&7; crm == 0 && op2 == 7 || crm == 1 || crm == 3 { // PAC: x16, x17, x30
				x.reads = 1<<16 | 1<<17 | 1<<30
			}
		case w&0xFFFFF01F == 0xD503301F: // barriers
		default:
			x.reads, x.writes = regUse(w)
		}
	}
	liveIn = make([]uint32, n)
	out := func(x *insn) uint32 {
		o := x.extra
		for _, s := range x.succ {
			if s >= 0 {
				o |= liveIn[s]
			}
		}
		return o
	}
	for pass := 0; ; pass++ {
		if pass == maxPasses {
			return nil, nil
		}
		changed := false
		for i := n - 1; i >= 0; i-- {
			x := &in[i]
			if v := x.reads | out(x)&^x.writes; v != liveIn[i] {
				liveIn[i], changed = v, true
			}
		}
		if !changed {
			break
		}
	}
	liveOut = make([]uint32, n)
	for i := range n {
		liveOut[i] = out(&in[i])
	}
	return liveOut, liveIn
}

// fields is the set of registers that w's register fields can name, and
// the second registers of the pairs of CASP.
func fields(w uint32) uint32 {
	f := uint32(1<<(w&31) | 1<<(w>>5&31) | 1<<(w>>10&31) | 1<<(w>>16&31))
	if w&0xBFA07C00 == 0x08207C00 { // CASP
		f |= 1<<(w&31+1) | 1<<(w>>16&31+1)
	}
	return f
}

// regUse tells which general registers (a bit each, x0..x30) w reads and
// writes all of, for what is common in compiled code; for the rest, it
// reads all its fields could name and writes none. Branches are
// liveness's.
func regUse(w uint32) (reads, writes uint32) {
	rd, rn, rm, ra := w&31, w>>5&31, w>>16&31, w>>10&31
	bit := func(r uint32) uint32 { return 1 << r & allRegs } // not SP or ZR
	switch {
	case w&0x1F000000 == 0x10000000: // ADR, ADRP
		return 0, bit(rd)
	case w&0x1F800000 == 0x11000000, // ADD, SUB immediate (Rd: SP if not S)
		w&0x1F800000 == 0x12000000,                 // AND, ORR, EOR, ANDS immediate
		w&0x1F800000 == 0x13000000 && w>>29&3 != 1: // SBFM, UBFM
		return bit(rn), bit(rd)
	case w&0x1F800000 == 0x12800000 && w>>29&3 != 1: // MOVN, MOVZ, MOVK
		if w>>29&3 == 3 { // MOVK
			return bit(rd), 0
		}
		return 0, bit(rd)
	case w&0x1F000000 == 0x0A000000, // logical shifted register
		w&0x1F200000 == 0x0B000000, // ADD, SUB shifted register
		w&0x1FE00000 == 0x1A000000, // ADC, SBC
		w&0x1FE00800 == 0x1A800000, // CSEL, CSINC, CSINV, CSNEG
		w&0x5FE00000 == 0x1AC00000, // data processing, 2 sources
		w&0x1F800000 == 0x13800000: // EXTR
		return bit(rn) | bit(rm), bit(rd)
	case w&0x1F200000 == 0x0B200000: // ADD, SUB extended register (Rd, Rn: SP if not S)
		return bit(rn) | bit(rm), bit(rd)
	case w&0x5FFF0000 == 0x5AC00000: // data processing, 1 source: RBIT, REV, CLZ (not PAC)
		return bit(rn), bit(rd)
	case w&0x1F000000 == 0x1B000000: // data processing, 3 sources
		return bit(rn) | bit(rm) | bit(ra), bit(rd)
	}
	if _, _, ok := loadStore(w); ok {
		return loadStoreUse(w)
	}
	return fields(w) & allRegs, 0
}

// loadStoreUse is regUse for loads and stores.
func loadStoreUse(w uint32) (reads, writes uint32) {
	if _, _, ok := loadInto(w); !ok {
		if w&0x3F000000 == 0x08000000 {
			return allRegs, 0 // exclusives, CAS: CASP uses registers next to its fields
		}
		return fields(w) & allRegs, 0
	}
	rt, rn, rt2, rm := w&31, w>>5&31, w>>10&31, w>>16&31
	bit := func(r uint32) uint32 { return 1 << r & allRegs }
	reads = bit(rn)
	switch {
	case w&0x3A000000 == 0x38000000: // one register
		if w>>24&1 == 0 && w>>21&1 == 1 { // register offset
			reads |= bit(rm)
		}
		return reads, bit(rt)
	case w&0x3A000000 == 0x28000000: // pair
		return reads, bit(rt) | bit(rt2)
	case w&0xBFE00000 == 0x88600000: // LDXP, LDAXP
		return reads, bit(rt) | bit(rt2)
	}
	return reads, bit(rt) // LDXR, LDAR
}

// loadInto reports whether w loads general registers from memory, one of
// them, d, not used otherwise (for the address) and not written back to;
// plain is w without writeback.
func loadInto(w uint32) (d int, plain uint32, ok bool) {
	rt, rn, rt2, rm := int(w&31), int(w>>5&31), int(w>>10&31), int(w>>16&31)
	if rt == 31 || rt == rn {
		return 0, 0, false
	}
	switch {
	case w&0x3A000000 == 0x38000000 && w>>26&1 == 0: // one register
		size, opc := w>>30, w>>22&3
		if opc == 0 || size == 3 && opc == 2 || size >= 2 && opc == 3 {
			return 0, 0, false // a store, PRFM, unallocated
		}
		if w>>24&1 == 1 { // unsigned offset
			return rt, w, true
		}
		if w>>21&1 == 1 {
			if w>>10&3 == 2 && rm != rt { // register offset
				return rt, w, true
			}
			return 0, 0, false // atomics, LDRAA
		}
		switch w >> 10 & 3 {
		case 0: // unscaled
			return rt, w, true
		case 1: // post-index: no offset
			return rt, w &^ (0x1FF<<12 | 3<<10), true
		case 3: // pre-index: the offset
			return rt, w &^ (3 << 10), true
		}
		return 0, 0, false // unprivileged
	case w&0x3A000000 == 0x28000000 && w>>26&1 == 0 && w>>22&1 == 1: // pair
		if w>>30 == 3 || rt2 == rt {
			return 0, 0, false
		}
		switch w >> 23 & 3 {
		case 0, 2: // no-allocate, offset
			return rt, w, true
		case 1: // post-index: no offset
			return rt, w&^(3<<23|0x7F<<15) | 2<<23, true
		case 3: // pre-index: the offset
			return rt, w&^(3<<23) | 2<<23, true
		}
	case w&0x3FE00000 == 0x08400000, w&0x3FE00000 == 0x08C00000: // LDXR, LDAXR, LDAR, LDLAR
		return rt, w, true
	case w&0xBFE00000 == 0x88600000 && rt2 != rt: // LDXP, LDAXP
		return rt, w, true
	}
	return 0, 0, false
}

// scratch picks a register to borrow for w: one that none of its register
// fields can name.
func scratch(w uint32) int {
	f := fields(w)
	for r := 17; ; r-- {
		if f&(1<<r) == 0 {
			return r
		}
	}
}

// spill and unspill keep xr at SP+SpillOff: stur, ldur.
const spillImm = SpillOff & 0x1FF

func spill(r int) uint32   { return 0xF8000000 | spillImm<<12 | 31<<5 | uint32(r) }
func unspill(r int) uint32 { return 0xF8400000 | spillImm<<12 | 31<<5 | uint32(r) }

// loadStore reports whether w accesses memory through its base register
// (bits 9:5), and by how much a writeback moves it (wb, with wbReg >= 0:
// by that register).
func loadStore(w uint32) (rn int, wb writebackKind, ok bool) {
	rn = int(w >> 5 & 31)
	switch {
	case w&0xBFBF0000 == 0x0C000000: // SIMD multiple structures
		return rn, writebackKind{}, true
	case w&0xBFA00000 == 0x0C800000: // ... post-index
		return rn, simdWriteback(w, true), true
	case w&0xBF9F0000 == 0x0D000000: // SIMD single structure
		return rn, writebackKind{}, true
	case w&0xBF800000 == 0x0D800000: // ... post-index
		return rn, simdWriteback(w, false), true
	case w&0x3F000000 == 0x08000000: // exclusive, acquire/release, CAS
		return rn, writebackKind{}, true
	case w&0x3F200C00 == 0x19000000: // LDAPUR, STLUR
		return rn, writebackKind{}, true
	case w&0x3A000000 == 0x28000000: // pair
		if w>>23&1 == 0 && w>>24&1 == 1 { // signed offset
			return rn, writebackKind{}, true
		}
		if w>>23&3 == 0 { // no-allocate
			return rn, writebackKind{}, true
		}
		var scale uint
		if w>>26&1 == 0 {
			scale = 2 + uint(w>>31&1)
		} else {
			scale = 2 + uint(w>>30&3)
		}
		return rn, writebackKind{imm: sext(w>>15, 7) << scale, on: true}, true
	case w&0x3A000000 == 0x38000000: // register: immediate, register offset
		if w>>24&1 == 1 { // unsigned offset
			return rn, writebackKind{}, true
		}
		if w>>21&1 == 0 {
			switch w >> 10 & 3 {
			case 1, 3: // post-index, pre-index
				return rn, writebackKind{imm: sext(w>>12, 9), on: true}, true
			}
			return rn, writebackKind{}, true // unscaled, unprivileged
		}
		switch w >> 10 & 3 {
		case 2, 0: // register offset, atomics
			return rn, writebackKind{}, true
		}
	}
	return 0, writebackKind{}, false
}

type writebackKind struct {
	on  bool
	imm int64
	reg int // by this register, if rOn
	rOn bool
}

// simdWriteback is the writeback of a post-indexed SIMD load or store.
func simdWriteback(w uint32, multiple bool) writebackKind {
	if rm := int(w >> 16 & 31); rm != 31 {
		return writebackKind{on: true, reg: rm, rOn: true}
	}
	q := int64(8)
	if w>>30&1 == 1 {
		q = 16
	}
	if multiple {
		regs := map[uint32]int64{0: 4, 2: 4, 4: 3, 6: 3, 7: 1, 8: 2, 10: 2}[w>>12&15]
		return writebackKind{on: true, imm: regs * q}
	}
	opcode, size := w>>13&7, w>>10&3
	selem := int64(opcode&1<<1|w>>21&1) + 1
	var esize int64
	switch opcode >> 1 {
	case 0:
		esize = 1
	case 1:
		esize = 2
	case 2:
		if size&1 == 0 {
			esize = 4
		} else {
			esize = 8
		}
	case 3: // replicate
		esize = 1 << size
	}
	return writebackKind{on: true, imm: selem * esize}
}

func writeback(out []uint32, w uint32, rn int, wb writebackKind) []uint32 {
	switch {
	case !wb.on:
		return out
	case wb.rOn:
		return append(out, addReg(rn, rn, wb.reg))
	case wb.imm >= 0:
		return append(out, 0x91000000|uint32(wb.imm)<<10|uint32(rn)<<5|uint32(rn))
	default:
		return append(out, 0xD1000000|uint32(-wb.imm)<<10|uint32(rn)<<5|uint32(rn))
	}
}

// adjust puts in xs (not r) the address that register r holds, or its
// alias if it is below 4 GB: r | clz(r)>>5 << AliasBit. (0 becomes 1<<47,
// which faults as no address: the stub emulates the access.)
func adjust(out []uint32, r, s int) []uint32 {
	d := uint32(s)
	return append(out,
		0xDAC01000|uint32(r)<<5|d,                    // clz xs, xr
		0xD345FC00|d<<5|d,                            // lsr xs, xs, #5
		0xAA000000|d<<16|AliasBit<<10|uint32(r)<<5|d, // orr xs, xr, xs, lsl #46
	)
}

// aliasOf is adjust for AllRegs, in one instruction: xs = xr | AliasBase.
// Programs other than Go's have nothing between 4 GB and AliasBase (mm
// maps from the top down, and the stack is at the top), and AliasBase is
// set in the addresses above it; the rest are emulated: what the stub
// finds no memory at, beyond the alias, with memory below AliasBase
// (handleXlate).
func aliasOf(out []uint32, r, s int) []uint32 {
	// orr xs, xr, #1<<46: N=1, immr=18 (a one rotated right to bit 46), imms=0
	return append(out, 0xB2400000|(64-AliasBit)<<16|uint32(r)<<5|uint32(s))
}

// literalAsOffset turns a load of a literal into the load from [x18].
func literalAsOffset(w uint32) (uint32, bool) {
	rt := w & 31
	switch w>>26&1<<2 | w>>30&3 {
	case 0: // LDR Wt
		return 0xB9400000 | 18<<5 | rt, true
	case 1: // LDR Xt
		return 0xF9400000 | 18<<5 | rt, true
	case 2: // LDRSW
		return 0xB9800000 | 18<<5 | rt, true
	case 4: // LDR St
		return 0xBD400000 | 18<<5 | rt, true
	case 5: // LDR Dt
		return 0xFD400000 | 18<<5 | rt, true
	case 6: // LDR Qt
		return 0x3DC00000 | 18<<5 | rt, true
	}
	return 0, false // PRFM
}

const nop = 0xD503201F

// isSVC reports whether w is an svc: a system call for Linux whatever its
// immediate (svc #0x80 would be one of macOS's, which must not run).
func isSVC(w uint32) bool { return w&0xFFE0001F == 0xD4000001 }

func sext(x uint32, bits uint) int64 {
	return int64(int32(x<<(32-bits)) >> (32 - bits))
}

func pair(op uint32, t1, t2, n, imm int) uint32 {
	return op | uint32(imm/8)&0x7F<<15 | uint32(t2)<<10 | uint32(n)<<5 | uint32(t1)
}
func stpPre(t1, t2, n, imm int) uint32  { return pair(0xA9800000, t1, t2, n, imm) }
func ldpPost(t1, t2, n, imm int) uint32 { return pair(0xA8C00000, t1, t2, n, imm) }

// SyscallReturn reports whether ret is where the stub's code for system
// calls returns to in the translation (after the call of FastSVC), and
// the svc it stands for.
func (im *Image) SyscallReturn(ret uint64) (svc uint64, ok bool) {
	pc, start, ok := im.ToGuest(ret)
	if !ok || start || !im.Opts.FastSVC || !isSVC(binary.LittleEndian.Uint32(im.Text[pc-im.TextVA:])) ||
		ret != CodeVA+4*uint64(im.Starts[(pc-im.TextVA)/4])+8 {
		return 0, false
	}
	return pc, true
}

func addReg(d, n, m int) uint32 { return 0x8B000000 | uint32(m)<<16 | uint32(n)<<5 | uint32(d) }
func ldrImm(t, n int) uint32    { return 0xF9400000 | uint32(n)<<5 | uint32(t) }
func movk(d int, imm uint16, shift int) uint32 {
	return 0xF2800000 | uint32(shift/16)<<21 | uint32(imm)<<5 | uint32(d)
}

// orrImm is ORR with TableBase (bits 44 and 45), the one immediate used.
func orrImm(d, n int, imm uint64) uint32 {
	if imm != TableBase {
		panic("xlate: immediate")
	}
	// N=1, immr=20 (rotate right by 20: ones at 44..45), imms=1 (two ones).
	return 0xB2400000 | 20<<16 | 1<<10 | uint32(n)<<5 | uint32(d)
}

// movConst loads x.
func movConst(out []uint32, d int, x uint64) []uint32 {
	out = append(out, 0xD2800000|uint32(uint16(x))<<5|uint32(d)) // movz
	for sh := 16; sh < 64; sh += 16 {
		if v := uint16(x >> sh); v != 0 {
			out = append(out, movk(d, v, sh))
		}
	}
	return out
}
