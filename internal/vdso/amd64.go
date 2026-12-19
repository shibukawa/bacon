//go:build amd64

package vdso

import (
	"encoding/binary"
	"errors"
	"sync"
	"unsafe"
)

// The x86-64 vDSO computes the time from the TSC, which the guest reads
// with RDTSC, as the arm64 one does from the counter: the vvar page is the
// same, and the code is in amd64_amd64.s.

func code()
func codePC() unsafe.Pointer

// amd64Entries are the markers of the functions of code, in order, and
// the names each is exported as (with and without __vdso_, as on Linux).
var amd64Entries = []struct {
	mark  uint32
	names []string
}{
	{0xBAC10001, []string{"__vdso_clock_gettime", "clock_gettime"}},
	{0xBAC10002, []string{"__vdso_gettimeofday", "gettimeofday"}},
	{0xBAC10003, []string{"__vdso_time", "time"}},
	{0xBAC10004, []string{"__vdso_clock_getres", "clock_getres"}},
	{0xBAC10005, []string{"__vdso_getcpu", "getcpu"}},
	{0xBAC10006, []string{"__bacon_rt_sigreturn"}},
}

// RtSigreturnAMD64 is the symbol of the signal return trampoline: x86-64
// Linux has none in its vDSO (C libraries set SA_RESTORER), but bacon needs
// one for handlers set up without it.
const RtSigreturnAMD64 = "__bacon_rt_sigreturn"

const (
	markEnd  = 0xBAC1FFFF
	markVvar = 0xBAC0DDDD
	leaR8    = "\x4C\x8D\x05" // lea r8, [rip+disp32]
)

type amd64Text struct {
	code []byte
	at   map[uint32]int // where the function after each marker starts
}

var amd64Code = sync.OnceValues(func() (amd64Text, error) {
	text := unsafe.Slice((*byte)(codePC()), 4096)
	le := binary.LittleEndian
	at := map[uint32]int{}
	for i := 0; i+8 <= len(text); i++ {
		if text[i] != 0x0F || text[i+1] != 0x1F || text[i+2] != 0x84 || text[i+3] != 0 {
			continue
		}
		id := le.Uint32(text[i+4:])
		if id == markEnd {
			return amd64Text{append([]byte(nil), text[:i]...), at}, nil
		}
		at[id] = i + 8
	}
	return amd64Text{}, errors.New("vdso: the x86-64 code has no end")
})

// BuildAMD64 returns the x86-64 vDSO. The vvar page must be mapped right
// below it. Exported: __vdso_clock_gettime, __vdso_gettimeofday,
// __vdso_time, __vdso_clock_getres and __vdso_getcpu, version LINUX_2.6 as
// on Linux, and RtSigreturnAMD64.
func BuildAMD64() (*Image, error) {
	const textOff = 0x600 // after the tables, which twelve names make larger
	t, err := amd64Code()
	if err != nil {
		return nil, err
	}
	c, at := append([]byte(nil), t.code...), t.at
	le := binary.LittleEndian
	patched := 0
	for i := 0; i+7 <= len(c); i++ {
		if string(c[i:i+3]) == leaR8 && le.Uint32(c[i+3:]) == markVvar {
			// From the end of the instruction to the vvar page.
			le.PutUint32(c[i+3:], uint32(int32(-(PageSize + textOff + i + 7))))
			patched++
		}
	}
	if patched != 3 {
		return nil, errors.New("vdso: the x86-64 code is not as expected")
	}
	var syms []Symbol
	for n, e := range amd64Entries {
		start, ok := at[e.mark]
		if !ok {
			return nil, errors.New("vdso: the x86-64 code lacks a function")
		}
		end := len(c)
		if n+1 < len(amd64Entries) {
			end = at[amd64Entries[n+1].mark] - 8
		}
		for _, name := range e.names {
			syms = append(syms, Symbol{name, start, end - start})
		}
	}
	return Build(62 /* EM_X86_64 */, "linux-vdso.so.1", "LINUX_2.6", c, syms, textOff)
}
