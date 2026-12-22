package kernel

// iptables and ip6tables (legacy, through the raw socket's sockopts) for
// Android, without filtering: netd lists and replaces the tables at boot
// and stops if it cannot. The kernel holds each table as the blob that
// iptables gave it, as bpf(2) holds maps without running programs; no
// packet ever goes through a rule, and the counters stay 0.

import (
	"bytes"
	"encoding/binary"
	"sync"

	. "github.com/shibukawa/bacon/internal/linux"
)

const (
	iptSoSetReplace     = 64
	iptSoSetAddCounters = 65
	iptSoGetInfo        = 64
	iptSoGetEntries     = 65
	iptSoGetRevMatch    = 66
	iptSoGetRevTarget   = 67
	ip6tSoGetRevMatch   = 68 // ip6tables' are two further
	ip6tSoGetRevTarget  = 69

	solIP   = 0
	solIPv6 = 41

	iptGetinfoSize = 84 // struct ipt_getinfo (and ip6t_)
	iptReplaceSize = 96 // struct ipt_replace, to its entries
	iptGetEntries  = 40 // struct ipt_get_entries, to its entries

	xtStandardTarget = 40 // struct xt_standard_target, aligned
	xtErrorTarget    = 64 // struct xt_error_target, aligned
)

// nfTable is a table as iptables gave it (or as it is at boot).
type nfTable struct {
	validHooks uint32
	hookEntry  [5]uint32
	underflow  [5]uint32
	numEntries uint32
	entries    []byte
}

type netfilter struct {
	mu     sync.Mutex
	tables map[[2]any]*nfTable // (family, name)
}

// nfEntrySize is the size of struct ipt_entry or ip6t_entry, before the
// matches and the target, and where its target_offset is (next_offset
// follows).
func nfEntrySize(family int) (size, targetOffset int) {
	if family == AF_INET6 {
		return 168, 140
	}
	return 112, 88
}

// nfBootTable is a table with its built-in chains, each with policy ACCEPT,
// and the error entry that ends a table.
func nfBootTable(family int, hooks uint32) *nfTable {
	le := binary.LittleEndian
	es, to := nfEntrySize(family)
	t := &nfTable{validHooks: hooks}
	for h := 0; h < 5; h++ {
		if hooks&(1<<h) == 0 {
			continue
		}
		e := make([]byte, es+xtStandardTarget)
		le.PutUint16(e[to:], uint16(es))
		le.PutUint16(e[to+2:], uint16(es+xtStandardTarget))
		le.PutUint16(e[es:], xtStandardTarget)        // target_size; name "" is standard
		le.PutUint32(e[es+32:], uint32(0xffffffff-1)) // verdict -NF_ACCEPT-1
		t.hookEntry[h], t.underflow[h] = uint32(len(t.entries)), uint32(len(t.entries))
		t.entries = append(t.entries, e...)
		t.numEntries++
	}
	e := make([]byte, es+xtErrorTarget)
	le.PutUint16(e[to:], uint16(es))
	le.PutUint16(e[to+2:], uint16(es+xtErrorTarget))
	le.PutUint16(e[es:], xtErrorTarget)
	copy(e[es+2:], "ERROR")
	copy(e[es+32:], "ERROR")
	t.entries = append(t.entries, e...)
	t.numEntries++
	return t
}

func (k *Kernel) netfilter() *netfilter {
	k.nfOnce.Do(func() {
		nf := &netfilter{tables: map[[2]any]*nfTable{}}
		// Hooks: PREROUTING 0, INPUT 1, FORWARD 2, OUTPUT 3, POSTROUTING 4.
		for _, fam := range []int{AF_INET, AF_INET6} {
			for name, hooks := range map[string]uint32{"filter": 0b01110, "nat": 0b11011, "mangle": 0b11111, "raw": 0b01001, "security": 0b01110} {
				nf.tables[[2]any{fam, name}] = nfBootTable(fam, hooks)
			}
		}
		k.nf = nf
	})
	return k.nf
}

// nfSock is a raw IP socket, which here only reaches iptables' sockopts.
type nfSock struct {
	fileBase
	family int
}

func (s *nfSock) Stat(*File) (Stat, error) {
	return Stat{Mode: S_IFSOCK | 0o777, Nlink: 1, Blksize: 4096}, nil
}

func (t *Thread) nfFile(fd int) (*nfSock, bool) {
	f, err := t.getFile(fd)
	if err != nil {
		return nil, false
	}
	defer f.DecRef()
	s, ok := f.Ops.(*nfSock)
	return s, ok
}

func cstr(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(b)
}

func (s *nfSock) setsockopt(t *Thread, level, name int, val, vlen uint64) uint64 {
	if level != solIP && level != solIPv6 {
		return 0
	}
	if !t.capable(capNetAdmin) {
		return errno(EPERM)
	}
	nf := t.P.k.netfilter()
	le := binary.LittleEndian
	switch name {
	case iptSoSetReplace:
		if vlen < iptReplaceSize || vlen > 64<<20 {
			return errno(EINVAL)
		}
		b := make([]byte, vlen)
		if t.P.MM.CopyIn(val, b) != nil {
			return errno(EFAULT)
		}
		size := uint64(le.Uint32(b[40:]))
		if iptReplaceSize+size > vlen {
			return errno(EINVAL)
		}
		key := [2]any{s.family, cstr(b[:32])}
		nf.mu.Lock()
		old := nf.tables[key]
		if old == nil {
			nf.mu.Unlock()
			return errno(ENOENT)
		}
		nt := &nfTable{validHooks: le.Uint32(b[32:]), numEntries: le.Uint32(b[36:]),
			entries: append([]byte(nil), b[iptReplaceSize:iptReplaceSize+size]...)}
		for h := range 5 {
			nt.hookEntry[h] = le.Uint32(b[44+4*h:])
			nt.underflow[h] = le.Uint32(b[64+4*h:])
		}
		nf.tables[key] = nt
		nf.mu.Unlock()
		// The counters of the rules replaced (none ever counted).
		if n, p := uint64(le.Uint32(b[84:])), le.Uint64(b[88:]); n > 0 && p != 0 {
			if n != uint64(old.numEntries) || t.P.MM.CopyOut(p, make([]byte, 16*n)) != nil {
				return errno(EFAULT)
			}
		}
		return 0
	case iptSoSetAddCounters:
		return 0
	}
	return errno(ENOPROTOOPT)
}

func (s *nfSock) getsockopt(t *Thread, level, name int, val, lenp uint64) uint64 {
	if level != solIP && level != solIPv6 {
		return errno(ENOPROTOOPT)
	}
	if !t.capable(capNetAdmin) {
		return errno(EPERM)
	}
	le := binary.LittleEndian
	var lb [4]byte
	if t.P.MM.CopyIn(lenp, lb[:]) != nil {
		return errno(EFAULT)
	}
	n := uint64(le.Uint32(lb[:]))
	nf := t.P.k.netfilter()
	switch name {
	case iptSoGetInfo:
		if n != iptGetinfoSize {
			return errno(EINVAL)
		}
		b := make([]byte, iptGetinfoSize)
		if t.P.MM.CopyIn(val, b[:32]) != nil {
			return errno(EFAULT)
		}
		nf.mu.Lock()
		tb := nf.tables[[2]any{s.family, cstr(b[:32])}]
		if tb == nil {
			nf.mu.Unlock()
			return errno(ENOENT)
		}
		le.PutUint32(b[32:], tb.validHooks)
		for h := range 5 {
			le.PutUint32(b[36+4*h:], tb.hookEntry[h])
			le.PutUint32(b[56+4*h:], tb.underflow[h])
		}
		le.PutUint32(b[76:], tb.numEntries)
		le.PutUint32(b[80:], uint32(len(tb.entries)))
		nf.mu.Unlock()
		return errno(t.P.MM.CopyOut(val, b))
	case iptSoGetEntries:
		if n < iptGetEntries {
			return errno(EINVAL)
		}
		b := make([]byte, iptGetEntries)
		if t.P.MM.CopyIn(val, b) != nil {
			return errno(EFAULT)
		}
		nf.mu.Lock()
		tb := nf.tables[[2]any{s.family, cstr(b[:32])}]
		if tb == nil {
			nf.mu.Unlock()
			return errno(ENOENT)
		}
		entries := tb.entries
		nf.mu.Unlock()
		if uint64(le.Uint32(b[32:])) != uint64(len(entries)) || n != iptGetEntries+uint64(len(entries)) {
			return errno(EAGAIN) // the table changed since GET_INFO, as Linux says
		}
		return errno(t.P.MM.CopyOut(val+iptGetEntries, entries))
	case iptSoGetRevMatch, iptSoGetRevTarget, ip6tSoGetRevMatch, ip6tSoGetRevTarget:
		return 0 // every revision there is
	}
	return errno(ENOPROTOOPT)
}
