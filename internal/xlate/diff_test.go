package xlate

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/shibukawa/bacon/internal/a64"
	"github.com/shibukawa/bacon/internal/testbin"
)

// goProgram builds a static Go program for linux/arm64 and returns its code
// segment, and where its .text section is in it (the rest is headers and
// such, which change from build to build).
func goProgram(t *testing.T) (text []byte, va uint64, code [2]uint64) {
	t.Helper()
	dir := t.TempDir()
	src := `package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"sort"
	"strings"
)

func main() {
	h := sha256.Sum256([]byte(strings.Repeat("x", len(os.Args))))
	s := []string{fmt.Sprint(h[0]), "b", "a"}
	sort.Strings(s)
	fmt.Println(s)
}
`
	os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o644)
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module p\ngo 1.24\n"), 0o644)
	cmd := exec.Command("go", "build", "-o", "p", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot build a Go program: %v: %s", err, out)
	}
	f, err := elf.Open(filepath.Join(dir, "p"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sec := f.Section(".text")
	if sec == nil {
		t.Fatal("no .text")
	}
	for _, ph := range f.Progs {
		if ph.Type == elf.PT_LOAD && ph.Flags&elf.PF_X != 0 {
			text = make([]byte, ph.Filesz&^3)
			ph.ReadAt(text, 0)
			return text, ph.Vaddr, [2]uint64{sec.Addr, sec.Addr + sec.Size}
		}
	}
	t.Fatal("no code")
	return nil, 0, [2]uint64{}
}

// Each kind of instruction of a real Go program, alone, does the same
// translated as it does as it is: with registers pointing into memory
// below 4 GB (through the alias) or above.
func TestTranslateEachInstruction(t *testing.T) {
	text, va, inText := goProgram(t)
	testEachInstruction(t, text, va, inText, Options{})
}

// So with AllRegs: for the Go program, and static programs in C, C++, Rust
// and others: those of package testbin that are not PIE, or the ones given
// in $BACON_XLATE_ELF (paths, separated by colons).
func TestTranslateEachInstructionAllRegs(t *testing.T) {
	t.Run("go", func(t *testing.T) {
		text, va, inText := goProgram(t)
		testEachInstruction(t, text, va, inText, Options{AllRegs: true})
	})
	elfs := filepath.SplitList(os.Getenv("BACON_XLATE_ELF"))
	if len(elfs) == 0 {
		dir, tests := testbin.Need(t)
		seen := map[string]bool{}
		for _, tb := range tests {
			if tb.Type == "static" && !seen[tb.File] {
				seen[tb.File] = true
				elfs = append(elfs, filepath.Join(dir, filepath.FromSlash(tb.File)))
			}
		}
	}
	for _, p := range elfs {
		t.Run(filepath.Base(p), func(t *testing.T) {
			text, va, inText := elfCode(t, p)
			testEachInstruction(t, text, va, inText, Options{AllRegs: true})
		})
	}
}

// elfCode returns the code segment of the executable at path, and where its
// .text is.
func elfCode(t *testing.T, path string) (text []byte, va uint64, code [2]uint64) {
	t.Helper()
	f, err := elf.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sec := f.Section(".text")
	if sec == nil {
		t.Fatal("no .text")
	}
	for _, ph := range f.Progs {
		if ph.Type == elf.PT_LOAD && ph.Flags&elf.PF_X != 0 {
			text = make([]byte, ph.Filesz&^3)
			ph.ReadAt(text, 0)
			return text, ph.Vaddr, [2]uint64{sec.Addr, sec.Addr + sec.Size}
		}
	}
	t.Fatal("no code")
	return nil, 0, [2]uint64{}
}

func testEachInstruction(t *testing.T, text []byte, va uint64, inText [2]uint64, opts Options) {
	im, err := Translate(text, va, opts)
	if err != nil {
		t.Fatal(err)
	}
	const (
		low   = 0x20_0000
		high  = 0x7000_0000_0000
		span  = 0x20000
		stack = 0x7100_0000_0000
	)
	pattern := make([]byte, span)
	for i := range pattern {
		pattern[i] = byte(i*13 + i>>8)
	}
	code := make([]byte, 4*len(im.Code))
	for i, w := range im.Code {
		binary.LittleEndian.PutUint32(code[4*i:], w)
	}
	table := im.Table()

	seen := map[uint32]bool{}
	tested, differ := 0, 0
	for i := int(inText[0] - va); i+4 <= int(inText[1]-va); i += 4 {
		w := binary.LittleEndian.Uint32(text[i:])
		// One of each encoding but for its registers and immediates is
		// enough; branches and memory accesses matter most.
		key := w & 0xFFC00000
		if w>>5&31 == 31 {
			key |= 1
		}
		if w&31 == w>>5&31 {
			key |= 2
		}
		if w>>16&31 == w>>5&31 {
			key |= 4
		}
		if ok, _, _ := branchReg(w); ok {
			continue // to a register's value: no translation (see Dispatch)
		}
		if !opts.AllRegs && (w>>5&31 == 18 || w&31 == 18) {
			continue // x18 is the translation's (Go leaves it alone)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		pc := va + uint64(i)
		// The register the translation may change: x18 for Go, or with
		// AllRegs one that the code after overwrites (Image.dead).
		free := 18
		if opts.AllRegs {
			free = -1
			if rn, _, ok := loadStore(w); ok && rn != 31 {
				if _, _, ok := loadInto(w); !ok {
					if d, ok := im.dead(i/4, w); ok {
						free = d
					}
				}
			}
		}
		for _, base := range []uint64{low, high} {
			init := func(c *a64.CPU) {
				for r := range 31 {
					c.X[r] = base + 0x400 + uint64(r)*0x10
				}
				c.SP = stack + 0x1000
				c.NZCV = 0x6000_0000
			}
			mem := func(alias bool) pages {
				m := pages{}
				m.put(va&^0xFFF, text[:]) // the code, for literal loads
				m.put(low, pattern)
				m.put(high, pattern)
				m.put(stack, make([]byte, 0x2000))
				if alias {
					for a := uint64(0); a < span; a += a64.PageSize {
						m[low+a+AliasBase] = m[low+a]
					}
					for a := uint64(0); a < uint64(len(text))+0x1000; a += a64.PageSize {
						if p, ok := m[va&^0xFFF+a]; ok {
							m[va&^0xFFF+a+AliasBase] = p
						}
					}
					m.put(CodeVA, code)
					m.put(TableBase+2*va, table)
				}
				return m
			}
			orig := mem(false)
			want := &a64.CPU{Bus: orig, Feat: a64.Features{LSE: true, RCPC: true}}
			init(want)
			want.PC = pc
			wx := want.Step()

			tr := mem(true)
			got := &a64.CPU{Bus: tr, Feat: a64.Features{LSE: true, RCPC: true}}
			init(got)
			got.PC, _ = im.ToNative(pc)
			end := CodeVA + 4*uint64(im.Starts[i/4+1])
			start := got.PC
			var gx *a64.Exception
			for n := 0; n < 20 && got.PC >= start && got.PC < end; n++ {
				if gx = got.Step(); gx != nil {
					break
				}
			}
			tested++
			if wx != nil && (wx.Kind == a64.ExcSVC || wx.Kind == a64.ExcSysReg) && gx != nil {
				continue // svc and TPIDR_EL0 go to the stub
			}
			if wx == nil && gx != nil && gx.Kind == a64.ExcBRK && gx.Imm == BrkSVC && !im.InText(want.PC) {
				continue // a branch out of the code: the stub interprets it
			}
			if (wx == nil) != (gx == nil) {
				differ++
				t.Errorf("%#x %08x base %#x: exception %v, translated %v", pc, w, base, wx, gx)
				continue
			}
			if wx != nil {
				ga := gx.Addr
				if ga >= AliasBase && ga < AliasBase+lowLimit || ga != wx.Addr && ga&^AliasBase == wx.Addr && wx.Addr >= 1<<47 {
					ga -= AliasBase // (or AliasBit set in no address at all)
				}
				if wx.Kind != gx.Kind || wx.Kind == a64.ExcDataAbort && wx.Addr != ga {
					differ++
					t.Errorf("%#x %08x base %#x: exception %d at %#x, translated %d at %#x", pc, w, base, wx.Kind, wx.Addr, gx.Kind, gx.Addr)
				}
				continue
			}
			// Where it went: the translation of the same instruction (or
			// the same address, if it has none).
			gpc := got.PC
			if g, start, ok := im.ToGuest(gpc); ok && start {
				gpc = g
			}
			bad := gpc != want.PC || got.SP != want.SP || got.NZCV != want.NZCV || got.V != want.V
			for r := range 31 {
				if r != free && got.X[r] != want.X[r] {
					bad = true
				}
			}
			if opts.AllRegs {
				at := uint64(stack + 0x1000 - -SpillOff) // where registers are kept
				copy(tr[at&^0xFFF][at&0xFFF:at&0xFFF+8], orig[at&^0xFFF][at&0xFFF:])
			}
			for _, a := range []uint64{low, high, stack} {
				for off := uint64(0); off < span && !bad; off += a64.PageSize {
					if p, ok := orig[a+off]; ok && !bytes.Equal(p, tr[a+off]) {
						bad = true
					}
				}
			}
			if bad {
				differ++
				if differ <= 20 {
					t.Errorf("%#x %08x base %#x: pc %#x sp %#x nzcv %#x; want %#x %#x %#x", pc, w, base, gpc, got.SP, got.NZCV, want.PC, want.SP, want.NZCV)
					for r := range 31 {
						if r != free && got.X[r] != want.X[r] {
							t.Errorf("   x%d = %#x, want %#x", r, got.X[r], want.X[r])
						}
					}
				}
			}
		}
	}
	t.Logf("%d cases, %d differ", tested, differ)
}
