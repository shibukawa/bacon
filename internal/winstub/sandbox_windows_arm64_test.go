package winstub

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ntCall makes the stub's thread make NT system call name with args, and
// returns its status.
func (p *probe) ntCall(name string, args ...uint64) uint32 {
	p.code(0, 0xD4000001|svcOf(p.t, name)<<5, insnBrk)
	regs := map[int]uint64{}
	for i, a := range args {
		regs[i] = a
	}
	ev := p.run(codeVA, regs)
	if ev.Code != StatusBreakpoint {
		p.t.Fatalf("%s: exception %#x at %#x", name, ev.Code, ev.Addr)
	}
	return uint32(p.ctx.X[0])
}

// data puts b at off in the data page, and returns its address.
func (p *probe) data(off int, b []byte) uint64 {
	copy(p.mem[4096+off:], b)
	return dataVA + uint64(off)
}

const statusAccessDenied = 0xC0000022

// What guest code can do with NT system calls: open bacon's process or the
// user's files, without the sandbox; neither, with it.
func TestSandbox(t *testing.T) {
	file := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, on := range []bool{false, true} {
		saved := sandboxOff
		if !on {
			sandboxOff = []string{"all"}
		}
		p := newProbe(t)
		sandboxOff = saved
		le := binary.LittleEndian

		// NtOpenProcess(&h, PROCESS_QUERY_LIMITED_INFORMATION, &oa, &cid)
		oa := make([]byte, 48)
		le.PutUint32(oa, 48)
		cid := make([]byte, 16)
		le.PutUint64(cid, uint64(os.Getpid()))
		st := p.ntCall("NtOpenProcess", p.data(0, make([]byte, 8)), windows.PROCESS_QUERY_LIMITED_INFORMATION, p.data(64, oa), p.data(128, cid))
		t.Logf("sandbox %v: open bacon: %#x", on, st)
		if on && st != statusAccessDenied || !on && st != 0 {
			t.Errorf("sandbox %v: NtOpenProcess of bacon: %#x", on, st)
		}

		// NtOpenFile(&h, FILE_READ_DATA|SYNCHRONIZE, &oa, &iosb, share, 0)
		name, _ := windows.UTF16FromString(`\??\` + file)
		name = name[:len(name)-1]
		nb := make([]byte, 2*len(name))
		for i, c := range name {
			le.PutUint16(nb[2*i:], c)
		}
		nameVA := p.data(1024, nb)
		us := make([]byte, 16)
		le.PutUint16(us, uint16(len(nb)))
		le.PutUint16(us[2:], uint16(len(nb)))
		le.PutUint64(us[8:], nameVA)
		le.PutUint64(oa[16:], p.data(192, us))
		le.PutUint32(oa[24:], 0x40) // OBJ_CASE_INSENSITIVE
		st = p.ntCall("NtOpenFile", p.data(0, make([]byte, 8)), windows.FILE_READ_DATA|windows.SYNCHRONIZE, p.data(64, oa), p.data(256, make([]byte, 16)), windows.FILE_SHARE_READ, 0x20 /* FILE_SYNCHRONOUS_IO_NONALERT */)
		t.Logf("sandbox %v: open %s: %#x", on, file, st)
		if on && st != statusAccessDenied || !on && st != 0 {
			t.Errorf("sandbox %v: NtOpenFile of the user's file: %#x", on, st)
		}

		if on {
			checkSandbox(t, p.s)
			// Nor another stub.
			q := newProbe(t)
			le.PutUint64(cid, uint64(p.s.PID))
			st = q.ntCall("NtOpenProcess", q.data(0, make([]byte, 8)), windows.PROCESS_QUERY_LIMITED_INFORMATION, q.data(64, make([]byte, 48)), q.data(128, cid))
			if st != statusAccessDenied {
				t.Errorf("NtOpenProcess of another stub: %#x", st)
			}
		}
	}
}

// checkSandbox checks the stub's integrity level and job.
func checkSandbox(t *testing.T, s *Stub) {
	var tok windows.Token
	if err := windows.OpenProcessToken(s.Proc, windows.TOKEN_QUERY, &tok); err != nil {
		t.Fatal(err)
	}
	defer tok.Close()
	var buf [16]uint64 // aligned
	var n uint32
	if err := windows.GetTokenInformation(tok, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&buf[0])), uint32(unsafe.Sizeof(buf)), &n); err != nil {
		t.Fatal(err)
	}
	label := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&buf[0]))
	if rid := label.Label.Sid.SubAuthority(0); rid != 0x1000 /* SECURITY_MANDATORY_LOW_RID */ {
		t.Errorf("integrity level %#x, want Low", rid)
	}
	var lim windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if err := windows.QueryInformationJobObject(s.Job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&lim)), uint32(unsafe.Sizeof(lim)), nil); err != nil {
		t.Fatal(err)
	}
	if lim.BasicLimitInformation.ActiveProcessLimit != 1 {
		t.Errorf("job: %+v", lim.BasicLimitInformation)
	}
	var in int32
	r, _, err := windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob").Call(uintptr(s.Proc), uintptr(s.Job), uintptr(unsafe.Pointer(&in)))
	if r == 0 || in == 0 {
		t.Errorf("stub not in its job: %v", err)
	}
}
