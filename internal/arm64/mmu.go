// Package arm64 builds AArch64 stage-1 translation tables (4KB granule,
// 48-bit VA) inside guest physical memory owned by the host.
package arm64

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	PageSize  = 4096
	PageShift = 12
	PageMask  = PageSize - 1
)

// Descriptor bits.
const (
	descValid = 1 << 0
	descTable = 1 << 1 // table (L0-2) or page (L3)
	attrIdx0  = 0 << 2 // MAIR attr 0: normal WB
	attrIdx1  = 1 << 2 // MAIR attr 1: device
	apEL0     = 1 << 6 // AP[1]: EL0 accessible
	apRO      = 1 << 7 // AP[2]: read only
	shInner   = 3 << 8
	accessF   = 1 << 10
	notGlobal = 1 << 11
	pxn       = 1 << 53
	uxn       = 1 << 54
	// Software bits [58:55], ignored by hardware.
	SwCOW    = 1 << 55 // page is copy-on-write
	SwShared = 1 << 56 // page backs a MAP_SHARED object

	oaMask = 0x0000_FFFF_FFFF_F000
)

// Prot is a Linux-like protection set.
type Prot uint8

const (
	ProtRead Prot = 1 << iota
	ProtWrite
	ProtExec
	ProtKernel // EL1 only (kernel stub)
)

// Recommended system register values for the guest.
const (
	// MAIR: attr0 = Normal WB RW-allocate, attr1 = Device-nGnRnE.
	MAIR = 0x00FF
	// SCTLR_EL1: M C SA SA0 I DZE UCT nTWI nTWE SPAN UCI + RES1 bits (11, 20, 22, 28, 29).
	SCTLR = 1<<0 | 1<<2 | 1<<3 | 1<<4 | 1<<11 | 1<<12 | 1<<14 | 1<<15 |
		1<<16 | 1<<18 | 1<<20 | 1<<22 | 1<<23 | 1<<26 | 1<<28 | 1<<29
	// CPACR_EL1: FPEN = 0b11 (no FP/SIMD trap at EL0/EL1).
	CPACR = 3 << 20
)

// TCR returns TCR_EL1 for 48-bit VA on both halves with the given IPS
// encoding. The MMU ignores the top byte of user addresses (TBI0), as in
// Linux: programs keep tags there (bionic's allocator does).
func TCR(ips uint64) uint64 {
	const (
		t0sz  = 16
		irgn0 = 1 << 8
		orgn0 = 1 << 10
		sh0   = 3 << 12
		tg0   = 0 << 14 // 4KB
		t1sz  = 16 << 16
		irgn1 = 1 << 24
		orgn1 = 1 << 26
		sh1   = 3 << 28
		tg1   = 2 << 30 // 4KB
		tbi0  = 1 << 37
	)
	return t0sz | irgn0 | orgn0 | sh0 | tg0 | t1sz | irgn1 | orgn1 | sh1 | tg1 | ips<<32 | tbi0
}

// IPSForBits converts a physical address width to the TCR.IPS encoding.
func IPSForBits(bits int) uint64 {
	switch {
	case bits <= 32:
		return 0
	case bits <= 36:
		return 1
	case bits <= 40:
		return 2
	case bits <= 42:
		return 3
	case bits <= 44:
		return 4
	case bits <= 48:
		return 5
	default:
		return 6
	}
}

// Memory is guest physical memory as seen by the host.
type Memory interface {
	Bytes(pa uint64, n int) []byte // must not cross the end of RAM
	AllocPage() (uint64, error)    // zeroed page
	FreePage(pa uint64)
}

// Tables is one translation regime root (one TTBR).
type Tables struct {
	mem  Memory
	Root uint64 // PA of L0 table
	high bool   // TTBR1 half
}

func New(mem Memory, high bool) (*Tables, error) {
	root, err := mem.AllocPage()
	if err != nil {
		return nil, err
	}
	return &Tables{mem: mem, Root: root, high: high}, nil
}

// Attach returns the hierarchy rooted at root in mem, which already holds
// it (guest RAM loaded from a checkpoint).
func Attach(mem Memory, root uint64, high bool) *Tables {
	return &Tables{mem: mem, Root: root, high: high}
}

func (t *Tables) entry(table uint64, idx uint64) []byte {
	return t.mem.Bytes(table+idx*8, 8)
}

func get(b []byte) uint64    { return binary.LittleEndian.Uint64(b) }
func put(b []byte, v uint64) { binary.LittleEndian.PutUint64(b, v) }

func index(va uint64, level int) uint64 {
	return (va >> (39 - 9*uint(level))) & 0x1FF
}

// walk returns the L3 entry slot for va, creating tables if alloc is set.
func (t *Tables) walk(va uint64, alloc bool) ([]byte, error) {
	table, err := t.leaf(va, alloc)
	if table == 0 {
		return nil, err
	}
	return t.entry(table, index(va, 3)), nil
}

// leaf returns the L3 table for va (0 if there is none), creating tables
// if alloc is set.
func (t *Tables) leaf(va uint64, alloc bool) (uint64, error) {
	table := t.Root
	for level := 0; level < 3; level++ {
		e := t.entry(table, index(va, level))
		d := get(e)
		if d&descValid == 0 {
			if !alloc {
				return 0, nil
			}
			pa, err := t.mem.AllocPage()
			if err != nil {
				return 0, err
			}
			d = pa | descValid | descTable
			put(e, d)
		}
		table = d & oaMask
	}
	return table, nil
}

// PTE builds an L3 page descriptor.
func PTE(pa uint64, prot Prot) uint64 {
	d := pa&oaMask | descValid | descTable | attrIdx0 | shInner | accessF
	if prot&ProtKernel == 0 {
		d |= apEL0 | notGlobal | pxn
		if prot&ProtExec == 0 {
			d |= uxn
		}
	} else {
		d |= uxn
		if prot&ProtExec == 0 {
			d |= pxn
		}
	}
	if prot&ProtWrite == 0 {
		d |= apRO
	}
	if prot&(ProtRead|ProtWrite|ProtExec) == 0 && prot&ProtKernel == 0 {
		// PROT_NONE: keep the mapping but make it inaccessible by clearing
		// the valid bit. The PA stays in the descriptor so it can be restored.
		d &^= descValid
	}
	return d
}

// Map installs a page mapping va -> pa. va and pa must be page aligned.
func (t *Tables) Map(va, pa uint64, prot Prot, sw uint64) error {
	if va&PageMask != 0 || pa&PageMask != 0 {
		return fmt.Errorf("arm64: unaligned map %#x -> %#x", va, pa)
	}
	e, err := t.walk(va, true)
	if err != nil {
		return err
	}
	put(e, PTE(pa, prot)|sw)
	return nil
}

// Lookup returns the raw descriptor for va (0 if no table path).
func (t *Tables) Lookup(va uint64) uint64 {
	e, _ := t.walk(va&^PageMask, false)
	if e == nil {
		return 0
	}
	return get(e)
}

// Set overwrites the raw descriptor for va (which must have a table path).
func (t *Tables) Set(va uint64, d uint64) error {
	e, err := t.walk(va&^PageMask, true)
	if err != nil {
		return err
	}
	put(e, d)
	return nil
}

// Unmap clears the descriptor for va and returns the previous one.
func (t *Tables) Unmap(va uint64) uint64 {
	e, _ := t.walk(va&^PageMask, false)
	if e == nil {
		return 0
	}
	d := get(e)
	put(e, 0)
	return d
}

// OA returns the output address of a descriptor.
func OA(d uint64) uint64 { return d & oaMask }

// Present reports whether the descriptor holds a page (valid or PROT_NONE).
func Present(d uint64) bool { return d&oaMask != 0 && d&descTable != 0 }

// Writable reports whether EL0 may write via the descriptor.
func Writable(d uint64) bool { return d&descValid != 0 && d&apRO == 0 }

// Readable reports whether EL0 may read via the descriptor.
func Readable(d uint64) bool { return d&descValid != 0 && d&apEL0 != 0 }

// MakeWritable / MakeReadOnly flip AP[2].
func MakeWritable(d uint64) uint64 { return d &^ apRO }
func MakeReadOnly(d uint64) uint64 { return d | apRO }

// ErrFault is returned when a VA has no usable mapping.
var ErrFault = errors.New("arm64: fault")

// Translate returns the PA for va if mapped and accessible for the access.
func (t *Tables) Translate(va uint64, write bool) (uint64, error) {
	d := t.Lookup(va)
	if d&descValid == 0 {
		return 0, ErrFault
	}
	if write && d&apRO != 0 {
		return 0, ErrFault
	}
	return OA(d) | va&PageMask, nil
}

// Range calls fn for every present L3 entry in [start, end).
func (t *Tables) Range(start, end uint64, fn func(va uint64, d uint64)) {
	t.rangeLevel(t.Root, 0, 0, start, end, fn)
}

func (t *Tables) rangeLevel(table uint64, level int, base, start, end uint64, fn func(uint64, uint64)) {
	span := uint64(1) << (39 - 9*uint(level))
	lo, hi := slots(base, span, start, end)
	for i := lo; i < hi; i++ {
		va := base + i*span
		d := get(t.entry(table, i))
		if level == 3 {
			if Present(d) {
				fn(va, d)
			}
			continue
		}
		if d&descValid == 0 {
			continue
		}
		t.rangeLevel(d&oaMask, level+1, va, start, end, fn)
	}
}

// Update calls fn for every present L3 entry in [start, end) and stores
// what it returns in its place (0 removes the page). It is Range and Set
// with each table looked up once.
func (t *Tables) Update(start, end uint64, fn func(va, d uint64) uint64) {
	t.updateLevel(t.Root, 0, 0, start, end, fn)
}

func (t *Tables) updateLevel(table uint64, level int, base, start, end uint64, fn func(uint64, uint64) uint64) {
	span := uint64(1) << (39 - 9*uint(level))
	if level == 3 {
		tab := t.mem.Bytes(table, PageSize)
		lo, hi := slots(base, span, start, end)
		for i := lo; i < hi; i++ {
			va := base + i*span
			if d := get(tab[i*8:]); Present(d) {
				if nd := fn(va, d); nd != d {
					put(tab[i*8:], nd)
				}
			}
		}
		return
	}
	lo, hi := slots(base, span, start, end)
	for i := lo; i < hi; i++ {
		va := base + i*span
		if d := get(t.entry(table, i)); d&descValid != 0 {
			t.updateLevel(d&oaMask, level+1, va, start, end, fn)
		}
	}
}

// Copy calls fn for every present L3 entry of t in [start, end), stores
// the first entry that it returns in t and the second in to at the same
// address (a fork). It stops at the first table that to cannot allocate;
// fn has seen only the entries that are in to.
func (t *Tables) Copy(to *Tables, start, end uint64, fn func(va, d uint64) (uint64, uint64)) error {
	return t.copyLevel(to, t.Root, 0, 0, start, end, fn)
}

func (t *Tables) copyLevel(to *Tables, table uint64, level int, base, start, end uint64, fn func(uint64, uint64) (uint64, uint64)) error {
	span := uint64(1) << (39 - 9*uint(level))
	if level == 3 {
		tab := t.mem.Bytes(table, PageSize)
		var dst []byte
		lo, hi := slots(base, span, start, end)
		for i := lo; i < hi; i++ {
			va := base + i*span
			d := get(tab[i*8:])
			if !Present(d) {
				continue
			}
			if dst == nil {
				leaf, err := to.leaf(va, true)
				if err != nil {
					return err
				}
				dst = to.mem.Bytes(leaf, PageSize)
			}
			nd, nc := fn(va, d)
			if nd != d {
				put(tab[i*8:], nd)
			}
			put(dst[i*8:], nc)
		}
		return nil
	}
	lo, hi := slots(base, span, start, end)
	for i := lo; i < hi; i++ {
		va := base + i*span
		if d := get(t.entry(table, i)); d&descValid != 0 {
			if err := t.copyLevel(to, d&oaMask, level+1, va, start, end, fn); err != nil {
				return err
			}
		}
	}
	return nil
}

// Free releases all table pages (not the mapped data pages).
func (t *Tables) Free() {
	t.freeLevel(t.Root, 0)
	t.Root = 0
}

func (t *Tables) freeLevel(table uint64, level int) {
	if level < 3 {
		for i := uint64(0); i < 512; i++ {
			d := get(t.entry(table, i))
			if d&descValid != 0 {
				t.freeLevel(d&oaMask, level+1)
			}
		}
	}
	t.mem.FreePage(table)
}

// slots returns the entries [lo, hi) of a table at base, of entries of span
// bytes each, that [start, end) touches: tables are walked from there, not
// through all 512 entries, since an address space has thousands of small
// mappings (Android apps: 5000) and each is walked on its own.
func slots(base, span, start, end uint64) (lo, hi uint64) {
	hi = 512
	if start > base {
		lo = min((start-base)/span, 512)
	}
	if end <= base {
		return lo, lo
	}
	if end-base < 512*span {
		hi = (end - base + span - 1) / span
	}
	return lo, max(hi, lo)
}
