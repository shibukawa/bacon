package container

import (
	"debug/macho"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/whptest"
)

// TestStaticProgramUsingX18 runs a static program at 0x400000 whose code
// uses x18 as C compilers do: for pointers, for calls through it, changed
// by a callee. The stub backend translates it with every register the
// program's (xlate.Options.AllRegs).
func TestStaticProgramUsingX18(t *testing.T) {
	whptest.Need(t)
	if runtime.GOARCH != "arm64" || runtime.GOOS != "darwin" {
		t.Skip("assembles arm64 code with the Mac's compiler")
	}
	store, err := image.Open(image.DefaultRoot())
	if err != nil {
		whptest.Skip(t, err)
	}
	im, err := store.Lookup("alpine")
	if err != nil {
		whptest.Skip(t, "needs the alpine image:", err)
	}
	code := assembleMac(t, `
	ldr x18, data
	adr x1, msg
	mov x2, #0
1:	ldrb w3, [x1, x2]
	strb w3, [x18, x2]
	add x2, x2, #1
	cmp x2, #9
	b.ne 1b
	mov x5, #1000
2:	adr x18, sub
	blr x18
	subs x5, x5, #1
	b.ne 2b
	ldr x18, data
	strb w0, [x18, #9]
	mov w4, #10
	strb w4, [x18, #10]
	mov x0, #1
	mov x1, x18
	mov x2, #11
	mov x8, #64 // write
	svc #0
	mov x0, #0
	mov x8, #94 // exit_group
	svc #0
sub:
	mov x18, #0x21
	mov x0, x18
	ret
data:
	.quad 0x410000
msg:
	.ascii "x18 works"
`)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x18"), staticELF(code, 0x400000, 0x410000), 0o755); err != nil {
		t.Fatal(err)
	}
	var out syncBuf
	c, err := Create(store, testID(), Spec{
		Image: im, RAM: 128 << 20, Stdout: &out, Stderr: &out,
		Binds: []Bind{{Host: dir, Guest: "/prog", ReadOnly: true}},
		Cmd:   []string{"/prog/x18"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Remove()
	defer c.Close()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if code := c.Wait(); code != 0 || out.String() != "x18 works!\n" {
		t.Fatalf("exit %d, output %q", code, out.String())
	}
}

// assembleMac assembles AArch64 code with the Mac's compiler.
func assembleMac(t *testing.T, src string) []byte {
	t.Helper()
	dir := t.TempDir()
	s, o := filepath.Join(dir, "a.s"), filepath.Join(dir, "a.o")
	if err := os.WriteFile(s, []byte(".text\n.p2align 2\n_start:\n"+src), 0o644); err != nil {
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
	b, err := f.Section("__text").Data()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// staticELF makes a static linux/arm64 executable of code at textVA, with
// a page of zeros for data at dataVA.
func staticELF(code []byte, textVA, dataVA uint64) []byte {
	const textOff = 0x1000
	b := make([]byte, textOff+len(code))
	le := binary.LittleEndian
	copy(b, "\x7fELF\x02\x01\x01")
	le.PutUint16(b[16:], 2)   // ET_EXEC
	le.PutUint16(b[18:], 183) // EM_AARCH64
	le.PutUint32(b[20:], 1)   // EV_CURRENT
	le.PutUint64(b[24:], textVA)
	le.PutUint64(b[32:], 64) // program headers
	le.PutUint16(b[52:], 64) // header size
	le.PutUint16(b[54:], 56) // program header size
	le.PutUint16(b[56:], 2)  // two of them
	ph := func(at int, flags uint32, off, va, filesz, memsz uint64) {
		le.PutUint32(b[at:], 1) // PT_LOAD
		le.PutUint32(b[at+4:], flags)
		le.PutUint64(b[at+8:], off)
		le.PutUint64(b[at+16:], va)
		le.PutUint64(b[at+24:], va)
		le.PutUint64(b[at+32:], filesz)
		le.PutUint64(b[at+40:], memsz)
		le.PutUint64(b[at+48:], 0x1000)
	}
	ph(64, 5, textOff, textVA, uint64(len(code)), uint64(len(code))) // R+X
	ph(64+56, 6, 0, dataVA, 0, 0x1000)                               // R+W
	copy(b[textOff:], code)
	return b
}
