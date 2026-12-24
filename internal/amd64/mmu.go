// Package amd64 builds x86-64 4-level page tables (4KB pages, 48-bit VA)
// inside guest physical memory owned by the host. Its API mirrors package
// arm64 so the address space code can use either through package pt.
package amd64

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

// Entry bits.
const (
	bitP  = 1 << 0
	bitRW = 1 << 1
	bitUS = 1 << 2
	bitA  = 1 << 5
	bitD  = 1 << 6
	bitNX = 1 << 63

	bitPWT  = 1 << 3
	bitPCD  = 1 << 4
	bitPAT4 = 1 << 7 // in an entry of a 4 KiB page
	// Software-available bits [11:9] and [62:52].
	SwCOW    = 1 << 9  // page is copy-on-write
	SwShared = 1 << 10 // page backs a MAP_SHARED object
	swAlloc  = 1 << 11 // entry holds a page (set even for PROT_NONE, where P=0)

	addrMask = 0x000F_FFFF_FFFF_F000
	// Non-leaf entries grant everything; leaves decide.
	tableBits = bitP | bitRW | bitUS | bitA
)

// Prot is a protection set.
type Prot uint8

const (
	ProtRead Prot = 1 << iota
	ProtWrite
	ProtExec
	ProtKernel // supervisor only
)

// Recommended control register values for a 64-bit user-only guest.
const (
	CR0 = 1<<0 | 1<<1 | 1<<4 | 1<<5 | 1<<16 | 1<<31 // PE MP ET NE WP PG
	CR4 = 1<<5 | 1<<9 | 1<<10                       // PAE OSFXSR OSXMMEXCPT
	// CR4OSXSAVE is added to CR4 if the guest has AVX; then XCR0 is set too.
	CR4OSXSAVE = 1 << 18
	// EFER: LME | LMA | NXE. SCE is deliberately clear so that the
	// SYSCALL instruction raises #UD, which the host intercepts.
	EFER = 1<<8 | 1<<10 | 1<<11
)

// Memory is guest physical memory as seen by the host.
type Memory interface {
	Bytes(pa uint64, n int) []byte
	AllocPage() (uint64, error)
	FreePage(pa uint64)
}

// Tables is one PML4 hierarchy.
type Tables struct {
	mem    Memory
	Root   uint64 // PA of the PML4
	kernel uint64 // the shared last PML4 entry (see KernelHalf), or 0
}

// KernelHalf is implemented by a Memory whose address spaces share
// supervisor-only mappings, the ring-0 stub of a hypervisor that delivers
// exceptions to the guest (KVM). Every hierarchy gets KernelEntry as its last
// PML4 entry (the top 512 GB), and Free leaves the tables below it alone.
// KernelEntry returns 0 when there is no such part.
type KernelHalf interface {
	KernelEntry() uint64
}

// KernelIndex is the PML4 index of the shared kernel half.
const KernelIndex = 511

func kernelEntry(mem Memory) uint64 {
	if k, ok := mem.(KernelHalf); ok {
		return k.KernelEntry()
	}
	return 0
}

// New allocates an empty hierarchy. high is accepted for API parity with
// arm64 (x86-64 uses a single root for both halves).
func New(mem Memory, high bool) (*Tables, error) {
	root, err := mem.AllocPage()
	if err != nil {
		return nil, err
	}
	t := &Tables{mem: mem, Root: root, kernel: kernelEntry(mem)}
	if t.kernel != 0 {
		put(t.entry(root, KernelIndex), t.kernel)
	}
	return t, nil
}

// Attach returns the hierarchy rooted at root in mem, which already holds
// it (guest RAM loaded from a checkpoint).
func Attach(mem Memory, root uint64, high bool) *Tables {
	return &Tables{mem: mem, Root: root, kernel: kernelEntry(mem)}
}

// TableEntry returns the table entry that maps the tables of t below
// PML4 index i, for sharing them with other hierarchies (KernelHalf).
func (t *Tables) TableEntry(i int) uint64 { return get(t.entry(t.Root, uint64(i))) }

func (t *Tables) entry(table uint64, idx uint64) []byte {
	return t.mem.Bytes(table+idx*8, 8)
}

func get(b []byte) uint64    { return binary.LittleEndian.Uint64(b) }
func put(b []byte, v uint64) { binary.LittleEndian.PutUint64(b, v) }

func index(va uint64, level int) uint64 {
	return (va >> (39 - 9*uint(level))) & 0x1FF
}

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
		if d&bitP == 0 {
			if !alloc {
				return 0, nil
			}
			pa, err := t.mem.AllocPage()
			if err != nil {
				return 0, err
			}
			d = pa | tableBits
			put(e, d)
		}
		table = d & addrMask
	}
	return table, nil
}

// The memory types of pages, as PAT, PCD and PWT of their entries, with the
// PAT that bacon gives the guest's CPUs (PAT): that of Linux, whose entries
// are WB, WC, UC-, UC, WB, WC, UC-, UC. Memory of the GPU that it writes
// without the CPU's caches must not be read through them: with KVM the
// guest's type decides (AMD), so its entries say so (MemWC, MemUC).
const (
	PAT     = 0x0007_0106_0007_0106
	MemWB   = 0
	MemWC   = bitPWT
	MemUC   = bitPCD | bitPWT
	MemMask = bitPAT4 | bitPCD | bitPWT
)

// PTE builds a leaf entry.
func PTE(pa uint64, prot Prot) uint64 {
	d := pa&addrMask | swAlloc | bitA | bitD
	if prot&(ProtRead|ProtWrite|ProtExec) != 0 || prot&ProtKernel != 0 {
		d |= bitP
	}
	if prot&ProtKernel == 0 {
		d |= bitUS
	}
	if prot&ProtWrite != 0 {
		d |= bitRW
	}
	if prot&ProtExec == 0 {
		d |= bitNX
	}
	return d
}

// Map installs a page mapping va -> pa.
func (t *Tables) Map(va, pa uint64, prot Prot, sw uint64) error {
	if va&PageMask != 0 || pa&PageMask != 0 {
		return fmt.Errorf("amd64: unaligned map %#x -> %#x", va, pa)
	}
	e, err := t.walk(va, true)
	if err != nil {
		return err
	}
	put(e, PTE(pa, prot)|sw)
	return nil
}

// Lookup returns the raw leaf entry for va (0 if no table path).
func (t *Tables) Lookup(va uint64) uint64 {
	e, _ := t.walk(va&^PageMask, false)
	if e == nil {
		return 0
	}
	return get(e)
}

// Set overwrites the raw leaf entry for va.
func (t *Tables) Set(va uint64, d uint64) error {
	e, err := t.walk(va&^PageMask, true)
	if err != nil {
		return err
	}
	put(e, d)
	return nil
}

// Unmap clears the entry for va and returns the previous one.
func (t *Tables) Unmap(va uint64) uint64 {
	e, _ := t.walk(va&^PageMask, false)
	if e == nil {
		return 0
	}
	d := get(e)
	put(e, 0)
	return d
}

// OA returns the physical address of an entry.
func OA(d uint64) uint64 { return d & addrMask }

// Present reports whether the entry holds a page (accessible or PROT_NONE).
func Present(d uint64) bool { return d&swAlloc != 0 }

// Valid reports whether user code can access the page at all.
func Valid(d uint64) bool { return d&bitP != 0 }

// Writable reports whether user code may write via the entry.
func Writable(d uint64) bool { return d&bitP != 0 && d&bitRW != 0 }

// Readable reports whether user code may read via the entry.
func Readable(d uint64) bool { return d&bitP != 0 && d&bitUS != 0 }

// Executable reports whether user code may execute via the entry.
func Executable(d uint64) bool { return Readable(d) && d&bitNX == 0 }

func MakeWritable(d uint64) uint64 { return d | bitRW }
func MakeReadOnly(d uint64) uint64 { return d &^ bitRW }

// RootValue is what goes into CR3 for this hierarchy. PCIDs are not used.
func RootValue(root uint64, asid uint16) uint64 { return root }

var ErrFault = errors.New("amd64: fault")

func (t *Tables) Translate(va uint64, write bool) (uint64, error) {
	d := t.Lookup(va)
	if d&bitP == 0 || write && d&bitRW == 0 {
		return 0, ErrFault
	}
	return OA(d) | va&PageMask, nil
}

// Range calls fn for every present leaf entry in [start, end).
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
		if d&bitP == 0 {
			continue
		}
		t.rangeLevel(d&addrMask, level+1, va, start, end, fn)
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
		if d := get(t.entry(table, i)); d&bitP != 0 {
			t.updateLevel(d&addrMask, level+1, va, start, end, fn)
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
		if d := get(t.entry(table, i)); d&bitP != 0 {
			if err := t.copyLevel(to, d&addrMask, level+1, va, start, end, fn); err != nil {
				return err
			}
		}
	}
	return nil
}

// Free releases the table pages (not the mapped pages).
func (t *Tables) Free() {
	t.freeLevel(t.Root, 0)
	t.Root = 0
}

func (t *Tables) freeLevel(table uint64, level int) {
	if level < 3 {
		for i := uint64(0); i < 512; i++ {
			d := get(t.entry(table, i))
			if level == 0 && i == KernelIndex && t.kernel != 0 && d == t.kernel {
				continue // shared by all hierarchies
			}
			if d&bitP != 0 {
				t.freeLevel(d&addrMask, level+1)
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
