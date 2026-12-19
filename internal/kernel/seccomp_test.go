package kernel

import (
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vm"
)

func stmt(code uint16, k uint32) bpfInsn { return bpfInsn{code: code, k: k} }
func jump(code uint16, k uint32, jt, jf uint8) bpfInsn {
	return bpfInsn{code: code, jt: jt, jf: jf, k: k}
}

func TestSeccompCheckProg(t *testing.T) {
	ret := stmt(bpfRET|bpfK, SECCOMP_RET_ALLOW)
	for _, c := range []struct {
		name string
		prog []bpfInsn
		ok   bool
	}{
		{"empty", nil, false},
		{"allow", []bpfInsn{ret}, true},
		{"no return at the end", []bpfInsn{stmt(bpfLD|bpfW|bpfABS, 0)}, false},
		{"load nr", []bpfInsn{stmt(bpfLD|bpfW|bpfABS, 0), ret}, true},
		{"load the last word", []bpfInsn{stmt(bpfLD|bpfW|bpfABS, 60), ret}, true},
		{"load past the data", []bpfInsn{stmt(bpfLD|bpfW|bpfABS, 64), ret}, false},
		{"unaligned load", []bpfInsn{stmt(bpfLD|bpfW|bpfABS, 2), ret}, false},
		{"half-word load", []bpfInsn{stmt(bpfLD|0x08|bpfABS, 0), ret}, false},
		{"indirect load", []bpfInsn{stmt(bpfLD|bpfW|0x40, 0), ret}, false},
		{"mod", []bpfInsn{stmt(bpfALU|0x90|bpfK, 3), ret}, false},
		{"div by constant 0", []bpfInsn{stmt(bpfALU|bpfDIV|bpfK, 0), ret}, false},
		{"div by X", []bpfInsn{stmt(bpfALU|bpfDIV|bpfX, 0), ret}, true},
		{"shift by 32", []bpfInsn{stmt(bpfALU|bpfLSH|bpfK, 32), ret}, false},
		{"jump past the end", []bpfInsn{jump(bpfJMP|bpfJEQ|bpfK, 0, 1, 0), ret}, false},
		{"jump to the end", []bpfInsn{jump(bpfJMP|bpfJEQ|bpfK, 0, 0, 1), ret, ret}, true},
		{"ja past the end", []bpfInsn{stmt(bpfJMP|bpfJA, 1), ret}, false},
		{"read scratch before writing", []bpfInsn{stmt(bpfLD|bpfMEM, 0), ret}, false},
		{"scratch", []bpfInsn{stmt(bpfST, 3), stmt(bpfLDX|bpfMEM, 3), ret}, true},
		{"scratch 16", []bpfInsn{stmt(bpfST, 16), ret}, false},
		// Written on one path only.
		{"scratch on one path", []bpfInsn{
			jump(bpfJMP|bpfJEQ|bpfK, 0, 0, 1),
			stmt(bpfST, 0),
			stmt(bpfLD|bpfMEM, 0), ret}, false},
		{"scratch on both paths", []bpfInsn{
			stmt(bpfST, 0),
			jump(bpfJMP|bpfJEQ|bpfK, 0, 0, 1),
			stmt(bpfST, 1),
			stmt(bpfLD|bpfMEM, 0), ret}, true},
		{"return X", []bpfInsn{stmt(bpfRET|bpfX, 0)}, false},
		{"return A", []bpfInsn{stmt(bpfRET|bpfA, 0)}, true},
	} {
		if err := seccompCheckProg(c.prog); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestSeccompRun(t *testing.T) {
	// The program libseccomp would make: check the architecture, then the
	// call, then an argument (both halves).
	prog := []bpfInsn{
		stmt(bpfLD|bpfW|bpfABS, 4), // arch
		jump(bpfJMP|bpfJEQ|bpfK, seccompArch, 1, 0),
		stmt(bpfRET|bpfK, SECCOMP_RET_KILL_PROCESS),
		stmt(bpfLD|bpfW|bpfABS, 0), // nr
		jump(bpfJMP|bpfJEQ|bpfK, SYS_GETPID, 0, 1),
		stmt(bpfRET|bpfK, SECCOMP_RET_ERRNO|uint32(EPERM)),
		jump(bpfJMP|bpfJEQ|bpfK, SYS_CLOSE, 0, 5),
		stmt(bpfLD|bpfW|bpfABS, 20), // args[0] high
		jump(bpfJMP|bpfJEQ|bpfK, 1, 0, 3),
		stmt(bpfLD|bpfW|bpfABS, 16), // args[0] low
		jump(bpfJMP|bpfJEQ|bpfK, 7, 0, 1),
		stmt(bpfRET|bpfK, SECCOMP_RET_TRAP|0x42),
		// Arithmetic on the rest: A = (nr * 2 + 1) / X, X = 3.
		stmt(bpfLD|bpfW|bpfABS, 0),
		stmt(bpfALU|bpfMUL|bpfK, 2),
		stmt(bpfALU|bpfADD|bpfK, 1),
		stmt(bpfLDX|bpfIMM, 3),
		stmt(bpfALU|bpfDIV|bpfX, 0),
		stmt(bpfST, 5),
		stmt(bpfLD|bpfIMM, SECCOMP_RET_ERRNO),
		stmt(bpfLDX|bpfMEM, 5),
		stmt(bpfALU|bpfOR|bpfX, 0),
		stmt(bpfRET|bpfA, 0),
	}
	if err := seccompCheckProg(prog); err != nil {
		t.Fatal(err)
	}
	f := &seccompFilter{prog: prog}
	run := func(nr uint64, args ...uint64) uint32 {
		e := &vm.Trap{Nr: nr}
		copy(e.Args[:], args)
		return (&Thread{}).seccompAction(&seccompState{mode: SECCOMP_MODE_FILTER, filter: f}, e)
	}
	if r := run(SYS_GETPID); r != SECCOMP_RET_ERRNO|uint32(EPERM) {
		t.Errorf("getpid: %#x", r)
	}
	if r := run(SYS_CLOSE, 1<<32|7); r != SECCOMP_RET_TRAP|0x42 {
		t.Errorf("close(1<<32|7): %#x", r)
	}
	if r := run(SYS_CLOSE, 7); r != SECCOMP_RET_ERRNO|uint32((2*SYS_CLOSE+1)/3) {
		t.Errorf("close(7): %#x", r)
	}
	if r := run(100); r != SECCOMP_RET_ERRNO|(2*100+1)/3 {
		t.Errorf("100: %#x", r)
	}
	// Division by X == 0 ends the program with 0, SECCOMP_RET_KILL_THREAD.
	z := &seccompFilter{prog: []bpfInsn{stmt(bpfLDX|bpfIMM, 0), stmt(bpfALU|bpfDIV|bpfX, 0), stmt(bpfRET|bpfK, SECCOMP_RET_ALLOW)}}
	var d [16]uint32
	if r := z.run(&d); r != 0 {
		t.Errorf("division by 0: %#x", r)
	}

	// Stacked: the most restrictive action wins; between equal actions, the
	// newest filter.
	top := &seccompFilter{prev: f, prog: []bpfInsn{
		stmt(bpfLD|bpfW|bpfABS, 0),
		jump(bpfJMP|bpfJEQ|bpfK, SYS_GETPID, 0, 1),
		stmt(bpfRET|bpfK, SECCOMP_RET_ERRNO|uint32(EACCES)),
		jump(bpfJMP|bpfJEQ|bpfK, SYS_CLOSE, 0, 1),
		stmt(bpfRET|bpfK, SECCOMP_RET_KILL_PROCESS),
		stmt(bpfRET|bpfK, SECCOMP_RET_ALLOW),
	}}
	both := &seccompState{mode: SECCOMP_MODE_FILTER, filter: top}
	for _, c := range []struct {
		nr   uint64
		want uint32
	}{
		{SYS_GETPID, SECCOMP_RET_ERRNO | uint32(EACCES)},
		{SYS_CLOSE, SECCOMP_RET_KILL_PROCESS},
		{100, SECCOMP_RET_ERRNO | (2*100+1)/3},
	} {
		if r := (&Thread{}).seccompAction(both, &vm.Trap{Nr: c.nr}); r != c.want {
			t.Errorf("stacked, %d: %#x, want %#x", c.nr, r, c.want)
		}
	}
}
