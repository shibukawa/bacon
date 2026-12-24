// Package loader loads Linux AArch64 ELF executables into a guest address
// space and builds the initial process stack (argv, envp, auxv).
package loader

import (
	"crypto/rand"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const pageSize = 4096

// Protection bits (Linux PROT_*).
const (
	ProtRead  = 1
	ProtWrite = 2
	ProtExec  = 4
)

// AddressSpace is the subset of the guest memory manager the loader needs.
type AddressSpace interface {
	// MapAnon maps zeroed anonymous memory. If fixed is false, addr is a hint
	// and the chosen address is returned.
	MapAnon(addr, length uint64, prot int, fixed bool, name string) (uint64, error)
	// MapFile maps file (from page aligned offset off) privately at the
	// fixed, page aligned addr. Pages are read on demand, so read-only
	// pages can be shared with other mappings of the same file.
	MapFile(addr, length uint64, prot int, file io.ReaderAt, off uint64, name string) error
	// Poke writes to guest memory ignoring protections.
	Poke(va uint64, b []byte) error
	// PIEBase is where position independent executables go.
	PIEBase() uint64
	// FindFree returns the start of a free range in the mmap area without
	// mapping it.
	FindFree(length uint64) (uint64, error)
	// SetBrk sets the initial program break.
	SetBrk(start uint64)
}

// Opener opens a file inside the container (used for PT_INTERP).
type Opener func(path string) (io.ReaderAt, error)

// Image describes what was loaded.
type Image struct {
	Entry      uint64 // where the CPU starts (interpreter entry if dynamic)
	ProgEntry  uint64 // AT_ENTRY
	Phdr       uint64
	Phent      uint64
	Phnum      uint64
	InterpBase uint64
	Brk        uint64
	Interp     string
	Auxv       []byte // as BuildStack put it on the stack
	// Where BuildStack put the strings of argv: what /proc/PID/cmdline
	// reads, as Linux's mm->arg_start and arg_end (programs rewrite them,
	// as Android's zygote names its children).
	ArgStart, ArgEnd uint64
}

var ErrNotELF = errors.New("exec format error")

type loaded struct {
	entry, phdr, base, end uint64
	phnum, phent           uint64
	interp                 string
}

// loadOne maps one ELF file. place picks the load address of a position
// independent file from its size and alignment.
func loadOne(as AddressSpace, r io.ReaderAt, name string, place func(size, align uint64) (uint64, error)) (*loaded, error) {
	f, err := elf.NewFile(r)
	if err != nil {
		return nil, ErrNotELF
	}
	if f.Class != elf.ELFCLASS64 || f.Machine != elfMachine || f.Data != elf.ELFDATA2LSB {
		return nil, ErrNotELF
	}
	if f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN {
		return nil, ErrNotELF
	}
	var bias uint64
	if f.Type == elf.ET_DYN {
		lo, size, align := loadSpan(f)
		addr, err := place(size, align)
		if err != nil {
			return nil, err
		}
		bias = addr - lo
	}
	l := &loaded{phent: 56, phnum: uint64(len(f.Progs))}
	var phoff uint64
	{
		var hdr [64]byte
		if _, err := r.ReadAt(hdr[:], 0); err != nil {
			return nil, err
		}
		phoff = binary.LittleEndian.Uint64(hdr[32:])
		l.phent = uint64(binary.LittleEndian.Uint16(hdr[54:]))
	}
	for _, p := range f.Progs {
		switch p.Type {
		case elf.PT_INTERP:
			b := make([]byte, p.Filesz)
			if _, err := p.ReadAt(b, 0); err != nil {
				return nil, err
			}
			for len(b) > 0 && b[len(b)-1] == 0 {
				b = b[:len(b)-1]
			}
			l.interp = string(b)
		case elf.PT_PHDR:
			l.phdr = p.Vaddr + bias
		case elf.PT_LOAD:
			if p.Memsz == 0 {
				continue
			}
			start := (p.Vaddr + bias) &^ (pageSize - 1)
			end := (p.Vaddr + bias + p.Memsz + pageSize - 1) &^ (pageSize - 1)
			prot := 0
			if p.Flags&elf.PF_R != 0 {
				prot |= ProtRead
			}
			if p.Flags&elf.PF_W != 0 {
				prot |= ProtWrite
			}
			if p.Flags&elf.PF_X != 0 {
				prot |= ProtExec
			}
			if err := mapSegment(as, r, p, bias, start, end, prot, name); err != nil {
				return nil, err
			}
			if p.Off <= phoff && phoff < p.Off+p.Filesz && l.phdr == 0 {
				l.phdr = p.Vaddr + bias + (phoff - p.Off)
			}
			if end > l.end {
				l.end = end
			}
		}
	}
	l.entry = f.Entry + bias
	l.base = bias
	return l, nil
}

// mapSegment maps one PT_LOAD segment covering the pages [start, end).
// The file part is mapped from the file, so that its pages come from the
// page cache; the rest of the last file page and anything beyond (.bss) is
// zero.
func mapSegment(as AddressSpace, r io.ReaderAt, p *elf.Prog, bias, start, end uint64, prot int, name string) error {
	va := p.Vaddr + bias
	if p.Filesz == 0 || (va-p.Off)&(pageSize-1) != 0 {
		// Nothing to map, or the file is not page congruent: copy it.
		if _, err := as.MapAnon(start, end-start, prot, true, name); err != nil {
			return fmt.Errorf("map segment %#x: %w", start, err)
		}
		if p.Filesz == 0 {
			return nil
		}
		b := make([]byte, p.Filesz)
		if _, err := p.ReadAt(b, 0); err != nil && err != io.EOF {
			return err
		}
		return as.Poke(va, b)
	}
	fileEnd := va + p.Filesz
	fileTop := min((fileEnd+pageSize-1)&^(pageSize-1), end)
	off := p.Off &^ (pageSize - 1)
	if err := as.MapFile(start, fileTop-start, prot, r, off, name); err != nil {
		return fmt.Errorf("map segment %#x: %w", start, err)
	}
	if p.Memsz > p.Filesz {
		if fileEnd < fileTop {
			// The last file page continues with whatever follows in the
			// file; the segment wants zeros there.
			if err := as.Poke(fileEnd, make([]byte, fileTop-fileEnd)); err != nil {
				return err
			}
		}
		if fileTop < end {
			if _, err := as.MapAnon(fileTop, end-fileTop, prot, true, name); err != nil {
				return fmt.Errorf("map segment %#x: %w", fileTop, err)
			}
		}
	}
	return nil
}

// loadSpan returns the lowest page, the total size and the alignment of the
// loadable segments.
func loadSpan(f *elf.File) (lo, size, align uint64) {
	lo, align = ^uint64(0), pageSize
	var hi uint64
	for _, p := range f.Progs {
		if p.Type != elf.PT_LOAD || p.Memsz == 0 {
			continue
		}
		lo = min(lo, p.Vaddr&^(pageSize-1))
		hi = max(hi, (p.Vaddr+p.Memsz+pageSize-1)&^(pageSize-1))
		if p.Align > align && p.Align&(p.Align-1) == 0 {
			align = p.Align
		}
	}
	if hi <= lo {
		return 0, pageSize, align
	}
	// Segment addresses are only congruent modulo align, so move the start
	// down to a multiple of it.
	lo &^= align - 1
	return lo, hi - lo, align
}

// Load loads exe (and its interpreter, via open) into as.
func Load(as AddressSpace, exe io.ReaderAt, open Opener) (*Image, error) {
	main, err := loadOne(as, exe, "elf", func(_, align uint64) (uint64, error) {
		return (as.PIEBase() + align - 1) &^ (align - 1), nil
	})
	if err != nil {
		return nil, err
	}
	img := &Image{
		Entry: main.entry, ProgEntry: main.entry,
		Phdr: main.phdr, Phent: main.phent, Phnum: main.phnum,
		Brk: main.end, Interp: main.interp,
	}
	if main.interp != "" {
		r, err := open(main.interp)
		if err != nil {
			return nil, fmt.Errorf("interpreter %s: %w", main.interp, err)
		}
		in, err := loadOne(as, r, main.interp, func(size, align uint64) (uint64, error) {
			addr, err := as.FindFree(size + align - pageSize)
			return (addr + align - pageSize) &^ (align - 1), err
		})
		if err != nil {
			return nil, fmt.Errorf("interpreter %s: %w", main.interp, err)
		}
		img.Entry = in.entry
		img.InterpBase = in.base
	}
	as.SetBrk(img.Brk)
	return img, nil
}

// Auxv tags.
const (
	AT_NULL         = 0
	AT_PHDR         = 3
	AT_PHENT        = 4
	AT_PHNUM        = 5
	AT_PAGESZ       = 6
	AT_BASE         = 7
	AT_FLAGS        = 8
	AT_ENTRY        = 9
	AT_UID          = 11
	AT_EUID         = 12
	AT_GID          = 13
	AT_EGID         = 14
	AT_PLATFORM     = 15
	AT_HWCAP        = 16
	AT_CLKTCK       = 17
	AT_SECURE       = 23
	AT_RANDOM       = 25
	AT_HWCAP2       = 26
	AT_EXECFN       = 31
	AT_SYSINFO_EHDR = 33
	AT_MINSIGSTKSZ  = 51
)

// StackOptions are the process credentials and features advertised in auxv.
type StackOptions struct {
	UID, EUID uint32
	GID, EGID uint32
	Secure    bool // AT_SECURE: libc ignores LD_PRELOAD and the like
	HWCap     uint64
	HWCap2    uint64
	ExecFn    string
	VDSO      uint64
	Platform  string // AT_PLATFORM ("aarch64", "x86_64")
	// Phdrs are program headers for the program to see instead of its
	// own (AT_PHDR), copied with the strings; their PT_PHDR is set to
	// where they are.
	Phdrs []byte
}

// setPHDR sets the address of the PT_PHDR among the 64-bit program headers
// b (phent bytes each) to at.
func setPHDR(b []byte, phent int, at uint64) {
	le := binary.LittleEndian
	for off := 0; phent >= 56 && off+phent <= len(b); off += phent {
		if le.Uint32(b[off:]) == 6 { // PT_PHDR
			le.PutUint64(b[off+16:], at) // p_vaddr
			le.PutUint64(b[off+24:], at) // p_paddr
		}
	}
}

// BuildStack writes argv/envp/auxv below top and returns the initial SP.
func BuildStack(as AddressSpace, top uint64, img *Image, argv, envp []string, o StackOptions) (uint64, error) {
	var strs []byte
	strOff := func(s string) uint64 {
		off := uint64(len(strs))
		strs = append(strs, s...)
		strs = append(strs, 0)
		return off
	}
	var argOff, envOff []uint64
	for _, a := range argv {
		argOff = append(argOff, strOff(a))
	}
	for _, e := range envp {
		envOff = append(envOff, strOff(e))
	}
	execfn := o.ExecFn
	if execfn == "" && len(argv) > 0 {
		execfn = argv[0]
	}
	execOff := strOff(execfn)
	plat := o.Platform
	if plat == "" {
		plat = defaultPlatform
	}
	platOff := strOff(plat)
	randOff := uint64(len(strs))
	rnd := make([]byte, 16)
	rand.Read(rnd)
	strs = append(strs, rnd...)
	phdrOff := uint64(0)
	if len(o.Phdrs) != 0 {
		for len(strs)%16 != 0 {
			strs = append(strs, 0)
		}
		phdrOff = uint64(len(strs))
		strs = append(strs, o.Phdrs...)
	}

	strBase := (top - uint64(len(strs))) &^ 15
	phdr := img.Phdr
	if len(o.Phdrs) != 0 {
		phdr = strBase + phdrOff
		setPHDR(strs[phdrOff:], int(img.Phent), phdr)
	}
	if err := as.Poke(strBase, strs); err != nil {
		return 0, err
	}

	secure := uint64(0)
	if o.Secure {
		secure = 1
	}
	auxv := []uint64{
		AT_PHDR, phdr,
		AT_PHENT, img.Phent,
		AT_PHNUM, img.Phnum,
		AT_PAGESZ, pageSize,
		AT_BASE, img.InterpBase,
		AT_FLAGS, 0,
		AT_ENTRY, img.ProgEntry,
		AT_UID, uint64(o.UID),
		AT_EUID, uint64(o.EUID),
		AT_GID, uint64(o.GID),
		AT_EGID, uint64(o.EGID),
		AT_PLATFORM, strBase + platOff,
		AT_HWCAP, o.HWCap,
		AT_HWCAP2, o.HWCap2,
		AT_CLKTCK, 100,
		AT_SECURE, secure,
		AT_RANDOM, strBase + randOff,
		AT_EXECFN, strBase + execOff,
		AT_MINSIGSTKSZ, 5120,
	}
	if o.VDSO != 0 {
		auxv = append(auxv, AT_SYSINFO_EHDR, o.VDSO)
	}
	auxv = append(auxv, AT_NULL, 0)

	n := 1 + len(argv) + 1 + len(envp) + 1 + len(auxv)
	sp := (strBase - uint64(n*8)) &^ 15
	words := make([]uint64, 0, n)
	words = append(words, uint64(len(argv)))
	for _, off := range argOff {
		words = append(words, strBase+off)
	}
	words = append(words, 0)
	for _, off := range envOff {
		words = append(words, strBase+off)
	}
	words = append(words, 0)
	words = append(words, auxv...)
	buf := make([]byte, 8*len(words))
	for i, w := range words {
		binary.LittleEndian.PutUint64(buf[8*i:], w)
	}
	if err := as.Poke(sp, buf); err != nil {
		return 0, err
	}
	img.Auxv = buf[len(buf)-8*len(auxv):]
	if len(argv) > 0 {
		img.ArgStart, img.ArgEnd = strBase+argOff[0], strBase+envOffOrEnd(envOff, execOff)
	} else {
		img.ArgStart, img.ArgEnd = 0, 0
	}
	return sp, nil
}

// envOffOrEnd is where the strings of argv end: at the first of envp, or at
// AT_EXECFN's without envp.
func envOffOrEnd(envOff []uint64, execOff uint64) uint64 {
	if len(envOff) > 0 {
		return envOff[0]
	}
	return execOff
}
