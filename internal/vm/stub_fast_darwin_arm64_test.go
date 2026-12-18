package vm

import (
	"debug/macho"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/arm64"
)

// The encodings of the fast path's code, against the system's assembler.
func TestFastEncodings(t *testing.T) {
	cases := []struct {
		w    uint32
		text string
	}{
		{stp(0, 1, 31, 32), "stp x0, x1, [sp, #32]"},
		{stp(28, 29, 1, 256), "stp x28, x29, [x1, #256]"},
		{ldp(0, 16, 31, 0), "ldp x0, x16, [sp]"},
		{ldp(14, 15, 19, 144), "ldp x14, x15, [x19, #144]"},
		{stpPre(16, 30, 31, -48), "stp x16, x30, [sp, #-48]!"},
		{ldpPost(16, 30, 31, 48), "ldp x16, x30, [sp], #48"},
		{str(17, 1, 168), "str x17, [x1, #168]"},
		{ldr(19, 19, 184), "ldr x19, [x19, #184]"},
		{ldr(30, 31, 24), "ldr x30, [sp, #24]"},
		{ldrLsl3(30, 1, 16), "ldr x30, [x1, x16, lsl #3]"},
		{addImm(0, 31, 48), "add x0, sp, #48"},
		{addImm(16, 16, 1), "add x16, x16, #1"},
		{subImm(31, 31, 32), "sub sp, sp, #32"},
		{subsImm(20, 20, 1), "subs x20, x20, #1"},
		{addLsl(1, 1, 16, 9), "add x1, x1, x16, lsl #9"},
		{cmpReg(30, 0), "cmp x30, x0"},
		{cmpImm(16, fastMaxVP), "cmp x16, #" + strconv.Itoa(fastMaxVP)},
		{cmpWImm(0, 2), "cmp w0, #2"},
		{mov(19, 1), "mov x19, x1"},
		{movn(16, 46), "mov x16, #-47"},
		{arm64.MOVK(1, 8, 32), "movk x1, #8, lsl #32"},
		{mrsNZCV(0), "mrs x0, nzcv"},
		{msrNZCV(0), "msr nzcv, x0"},
		{ldarW(0, 19), "ldar w0, [x19]"},
		{stlrW(0, 19), "stlr w0, [x19]"},
		{stlrW(31, 19), "stlr wzr, [x19]"},
		{ret, "ret"},
		{dmbISH, "dmb ish"},
		{stpPost(13, 14, 11, 16), "stp x13, x14, [x11], #16"},
		{ldpPost(13, 14, 9, 16), "ldp x13, x14, [x9], #16"},
		{arm64.MOVZ(1, 0x11, 0), "mov x1, #0x11"},
		{brk(brkNoBlock), "brk #" + strconv.Itoa(brkNoBlock)},
		{arm64.MOVZ(16, 515, 0), "mov x16, #515"},
		{arm64.SVC(0x80), "svc #0x80"},
	}
	var src strings.Builder
	src.WriteString(".text\n.globl _f\n_f:\n")
	for _, c := range cases {
		src.WriteString(c.text + "\n")
	}
	dir := t.TempDir()
	s, o := filepath.Join(dir, "a.s"), filepath.Join(dir, "a.o")
	if err := os.WriteFile(s, []byte(src.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cc", "-c", "-arch", "arm64", "-o", o, s).CombinedOutput(); err != nil {
		t.Skipf("no assembler: %v: %s", err, out)
	}
	f, err := macho.Open(o)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	text, err := f.Section("__text").Data()
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range cases {
		if want := binary.LittleEndian.Uint32(text[4*i:]); c.w != want {
			t.Errorf("%s: %#08x, want %#08x", c.text, c.w, want)
		}
	}
}
