// Package vdso builds the virtual dynamic shared object bacon maps into every
// process: a small ELF shared library whose functions answer
// clock_gettime and friends from a data page (vvar) that the host keeps up
// to date, without leaving the guest.
//
// The image is generated rather than linked: it is one page holding the ELF
// header, program and section headers, the dynamic symbol table with
// symbol versions, a SysV hash table and the code. Loaders find the symbols
// through PT_DYNAMIC (DT_HASH, DT_SYMTAB, DT_STRTAB, DT_VERSYM, DT_VERDEF),
// which is what glibc, musl and the Go runtime use.
package vdso

import (
	"bytes"
	"encoding/binary"
	"fmt"
)

// PageSize is the size of the image and of the vvar page.
const PageSize = 4096

// Symbol is an exported function at Off bytes into the code.
type Symbol struct {
	Name string
	Off  int
	Size int
}

// Image is a built vDSO.
type Image struct {
	Bytes   []byte         // exactly PageSize bytes
	TextOff int            // where the code starts in Bytes
	Syms    map[string]int // symbol -> offset in Bytes
}

const (
	ehdrSize = 64
	phdrSize = 56
	shdrSize = 64
	symSize  = 24
	dynSize  = 16
)

// ELF constants used here.
const (
	etDyn       = 3
	ptLoad      = 1
	ptDynamic   = 2
	pfX         = 1
	pfR         = 4
	shtProgbits = 1
	shtStrtab   = 3
	shtHash     = 5
	shtDynamic  = 6
	shtDynsym   = 11
	shtVerdef   = 0x6ffffffd
	shtVersym   = 0x6fffffff
	shfAlloc    = 2
	shfExec     = 4
	shfWrite    = 1

	dtNull      = 0
	dtHash      = 4
	dtStrtab    = 5
	dtSymtab    = 6
	dtStrsz     = 10
	dtSyment    = 11
	dtSoname    = 14
	dtVersym    = 0x6ffffff0
	dtVerdef    = 0x6ffffffc
	dtVerdefnum = 0x6ffffffd

	verFlgBase = 1
)

// textShndx is the section index of .text in the section headers below.
const textShndx = 6

// elfHash is the SysV ELF hash used by DT_HASH and Verdef.
func elfHash(name string) uint32 {
	var h uint32
	for i := 0; i < len(name); i++ {
		h = h<<4 + uint32(name[i])
		if g := h & 0xf0000000; g != 0 {
			h ^= g >> 24
		}
		h &^= 0xf0000000
	}
	return h
}

// Build lays out a vDSO for machine (ELF e_machine) with code exporting
// syms, all with version version (e.g. "LINUX_2.6.39"). textOff fixes where
// the code goes, because the code finds the vvar page relative to itself.
func Build(machine uint16, soname, version string, code []byte, syms []Symbol, textOff int) (*Image, error) {
	le := binary.LittleEndian
	img := make([]byte, PageSize)

	// String tables.
	var dynstr bytes.Buffer
	dynstr.WriteByte(0)
	addStr := func(b *bytes.Buffer, s string) uint32 {
		off := uint32(b.Len())
		b.WriteString(s)
		b.WriteByte(0)
		return off
	}
	sonameOff := addStr(&dynstr, soname)
	versionOff := addStr(&dynstr, version)
	nameOff := make([]uint32, len(syms))
	for i, s := range syms {
		nameOff[i] = addStr(&dynstr, s.Name)
	}
	var shstr bytes.Buffer
	shstr.WriteByte(0)
	secNames := []string{".hash", ".dynsym", ".dynstr", ".gnu.version", ".gnu.version_d", ".text", ".dynamic", ".shstrtab"}
	secNameOff := map[string]uint32{}
	for _, n := range secNames {
		secNameOff[n] = addStr(&shstr, n)
	}

	nsym := len(syms) + 1
	const nphdr = 2
	off := ehdrSize + nphdr*phdrSize
	align := func(a int) { off = (off + a - 1) &^ (a - 1) }

	align(8)
	hashOff := off
	nbucket := len(syms)
	if nbucket == 0 {
		nbucket = 1
	}
	off += 4 * (2 + nbucket + nsym)
	align(8)
	symOff := off
	off += symSize * nsym
	dynstrOff := off
	off += dynstr.Len()
	align(2)
	versymOff := off
	off += 2 * nsym
	align(4)
	verdefOff := off
	const verdefSize = 20 + 8
	off += 2 * verdefSize
	align(8)
	dynOff := off
	dyn := [][2]uint64{
		{dtHash, uint64(hashOff)}, {dtStrtab, uint64(dynstrOff)}, {dtSymtab, uint64(symOff)},
		{dtStrsz, uint64(dynstr.Len())}, {dtSyment, symSize}, {dtSoname, uint64(sonameOff)},
		{dtVersym, uint64(versymOff)}, {dtVerdef, uint64(verdefOff)}, {dtVerdefnum, 2}, {dtNull, 0},
	}
	off += dynSize * len(dyn)
	shstrOff := off
	off += shstr.Len()
	if off > textOff {
		return nil, fmt.Errorf("vdso: tables need %d bytes, text starts at %d", off, textOff)
	}
	shOff := textOff + len(code)
	shOff = (shOff + 7) &^ 7
	const nshdr = 9
	if shOff+nshdr*shdrSize > PageSize {
		return nil, fmt.Errorf("vdso: image does not fit in a page")
	}

	// ELF header.
	copy(img, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1, 0})
	le.PutUint16(img[16:], etDyn)
	le.PutUint16(img[18:], machine)
	le.PutUint32(img[20:], 1)
	le.PutUint64(img[24:], 0) // no entry point
	le.PutUint64(img[32:], ehdrSize)
	le.PutUint64(img[40:], uint64(shOff))
	le.PutUint16(img[52:], ehdrSize)
	le.PutUint16(img[54:], phdrSize)
	le.PutUint16(img[56:], nphdr)
	le.PutUint16(img[58:], shdrSize)
	le.PutUint16(img[60:], nshdr)
	le.PutUint16(img[62:], nshdr-1) // .shstrtab

	// Program headers: the whole page, and the dynamic section.
	ph := func(i int, typ, flags uint32, o, size, align uint64) {
		b := img[ehdrSize+i*phdrSize:]
		le.PutUint32(b[0:], typ)
		le.PutUint32(b[4:], flags)
		le.PutUint64(b[8:], o)
		le.PutUint64(b[16:], o) // vaddr == offset
		le.PutUint64(b[24:], o)
		le.PutUint64(b[32:], size)
		le.PutUint64(b[40:], size)
		le.PutUint64(b[48:], align)
	}
	ph(0, ptLoad, pfR|pfX, 0, PageSize, PageSize)
	ph(1, ptDynamic, pfR, uint64(dynOff), uint64(dynSize*len(dyn)), 8)

	// Hash table: nbucket, nchain, buckets, chains.
	h := img[hashOff:]
	le.PutUint32(h[0:], uint32(nbucket))
	le.PutUint32(h[4:], uint32(nsym))
	bucket := h[8:]
	chain := h[8+4*nbucket:]
	for i := len(syms) - 1; i >= 0; i-- {
		idx := uint32(i + 1)
		b := elfHash(syms[i].Name) % uint32(nbucket)
		le.PutUint32(chain[4*idx:], le.Uint32(bucket[4*b:]))
		le.PutUint32(bucket[4*b:], idx)
	}

	// Symbols (index 0 is the null symbol).
	out := &Image{TextOff: textOff, Syms: map[string]int{}}
	for i, s := range syms {
		b := img[symOff+(i+1)*symSize:]
		le.PutUint32(b[0:], nameOff[i])
		b[4] = 1<<4 | 2 // STB_GLOBAL, STT_FUNC
		le.PutUint16(b[6:], textShndx)
		le.PutUint64(b[8:], uint64(textOff+s.Off))
		le.PutUint64(b[16:], uint64(s.Size))
		out.Syms[s.Name] = textOff + s.Off
	}
	copy(img[dynstrOff:], dynstr.Bytes())

	// Versions: every symbol has version 2 (version), 1 is the base.
	for i := 1; i < nsym; i++ {
		le.PutUint16(img[versymOff+2*i:], 2)
	}
	vd := func(i int, flags, ndx uint16, name string, nameOff uint32, last bool) {
		b := img[verdefOff+i*verdefSize:]
		le.PutUint16(b[0:], 1) // vd_version
		le.PutUint16(b[2:], flags)
		le.PutUint16(b[4:], ndx)
		le.PutUint16(b[6:], 1) // vd_cnt
		le.PutUint32(b[8:], elfHash(name))
		le.PutUint32(b[12:], 20) // vd_aux
		if !last {
			le.PutUint32(b[16:], verdefSize)
		}
		le.PutUint32(b[20:], nameOff) // vda_name
	}
	vd(0, verFlgBase, 1, soname, sonameOff, false)
	vd(1, 0, 2, version, versionOff, true)

	for i, d := range dyn {
		le.PutUint64(img[dynOff+i*dynSize:], d[0])
		le.PutUint64(img[dynOff+i*dynSize+8:], d[1])
	}
	copy(img[shstrOff:], shstr.Bytes())
	copy(img[textOff:], code)

	// Section headers, for tools (debug/elf, gdb); loaders do not need them.
	sh := func(i int, name string, typ uint32, flags uint64, o, size int, link, info uint32, align, entsize uint64) {
		b := img[shOff+i*shdrSize:]
		le.PutUint32(b[0:], secNameOff[name])
		le.PutUint32(b[4:], typ)
		le.PutUint64(b[8:], flags)
		if flags&shfAlloc != 0 {
			le.PutUint64(b[16:], uint64(o))
		}
		le.PutUint64(b[24:], uint64(o))
		le.PutUint64(b[32:], uint64(size))
		le.PutUint32(b[40:], link)
		le.PutUint32(b[44:], info)
		le.PutUint64(b[48:], align)
		le.PutUint64(b[56:], entsize)
	}
	// Index: 1 .hash, 2 .dynsym, 3 .dynstr, 4 .gnu.version, 5 .gnu.version_d,
	// 6 .text, 7 .dynamic, 8 .shstrtab.
	sh(1, ".hash", shtHash, shfAlloc, hashOff, 4*(2+nbucket+nsym), 2, 0, 8, 4)
	sh(2, ".dynsym", shtDynsym, shfAlloc, symOff, symSize*nsym, 3, 1, 8, symSize)
	sh(3, ".dynstr", shtStrtab, shfAlloc, dynstrOff, dynstr.Len(), 0, 0, 1, 0)
	sh(4, ".gnu.version", shtVersym, shfAlloc, versymOff, 2*nsym, 2, 0, 2, 2)
	sh(5, ".gnu.version_d", shtVerdef, shfAlloc, verdefOff, 2*verdefSize, 3, 2, 4, 0)
	sh(6, ".text", shtProgbits, shfAlloc|shfExec, textOff, len(code), 0, 0, 16, 0)
	sh(7, ".dynamic", shtDynamic, shfAlloc|shfWrite, dynOff, dynSize*len(dyn), 3, 0, 8, dynSize)
	sh(8, ".shstrtab", shtStrtab, 0, shstrOff, shstr.Len(), 0, 0, 1, 0)

	out.Bytes = img
	return out, nil
}
