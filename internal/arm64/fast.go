package arm64

// The fast path of system calls (VCPUVectors with fast set): a few system
// calls that need nothing of the host but values that it keeps up to date
// are answered at EL1, in the vector page, without leaving the VM. A trip
// to the host and back costs some 1.8 us on Hypervisor.framework; these
// cost tens of nanoseconds. This is the arm64 version of the KVM stub's
// fast path (internal/vm/fast_linux_amd64.s).
//
// The lower-EL synchronous entry branches to the fast path, which looks at
// ESR_EL1 and x8 and goes on to the old entry (VCPUStubOff, which reports
// to the host) for anything else, with every register as it found it. The
// values are in the per-vCPU area at FastOff in the scratch page, which
// only EL1 can reach (TPIDR_EL1 points there). The host writes the
// thread's identity, signal mask and pending signals there before each run
// and reads the mask and set_tid_address back after it.
//
// rt_sigprocmask reads and writes user memory, with LDTR and STTR: the
// accesses are checked as EL0's, also with PSTATE.PAN set, so a pointer to
// the stub's pages or to a read-only page faults as the user's own access
// would. A fault there (a bad pointer, or a page that is not mapped yet)
// is taken at EL1 (the current-EL synchronous entry), whose fixup puts back
// the system call's ESR, ELR and SPSR and the registers and goes to the old
// entry: the host sees the system call as if the fast path had not been
// there. The fast path changes nothing until both accesses are done.
//
// Frame on the EL1 stack, below SP: x0-x5 at 0-40, ELR at 48, SPSR at 56,
// ESR at 64.

// The per-vCPU area of the fast path, at FastOff in the scratch page. The
// order is that of the KVM stub's (internal/vm/fast.go), whose host code
// arm64 shares.
const (
	FastOff     = 0x100
	FastEnabled = 0
	FastPID     = 8
	FastTID     = 16
	FastUID     = 24
	FastEUID    = 32
	FastGID     = 40
	FastEGID    = 48
	FastMask    = 56
	FastPending = 64
	FastTIDAddr = 72
	FastTIDSet  = 80
	FastSize    = 128
)

// Where the fast path and the fixup of its faults are in the vector page.
const (
	VCPUFastOff = 0x900
	fastFrame   = 80
)

// AArch64 Linux system call numbers that the fast path answers.
const (
	sysSetTIDAddress = 96
	sysRtSigprocmask = 135
	sysGetpid        = 172
	sysGetuid        = 174
	sysGeteuid       = 175
	sysGetgid        = 176
	sysGetegid       = 177
	sysGettid        = 178
)

// A tiny assembler for the fast path: 64-bit forms only.
type fastAsm struct {
	w      []uint32
	labels map[string]int
	fixes  []fastFix
}

type fastFix struct {
	at    int
	label string
	kind  int // fixB, fixCond (b.cond, cbz, cbnz), fixADR
}

const (
	fixB = iota
	fixCond
	fixADR
)

const (
	condEQ = 0
	condNE = 1
	condHS = 2
	condLO = 3
)

func (a *fastAsm) emit(w ...uint32) { a.w = append(a.w, w...) }
func (a *fastAsm) label(l string)   { a.labels[l] = len(a.w) }

func (a *fastAsm) ref(kind int, l string, w uint32) {
	a.fixes = append(a.fixes, fastFix{len(a.w), l, kind})
	a.emit(w)
}

func (a *fastAsm) b(l string)                  { a.ref(fixB, l, 0x14000000) }
func (a *fastAsm) bcond(cond uint32, l string) { a.ref(fixCond, l, 0x54000000|cond) }
func (a *fastAsm) cbz(rt int, l string)        { a.ref(fixCond, l, 0xB4000000|uint32(rt)) }
func (a *fastAsm) cbnz(rt int, l string)       { a.ref(fixCond, l, 0xB5000000|uint32(rt)) }
func (a *fastAsm) adr(rd int, l string)        { a.ref(fixADR, l, 0x10000000|uint32(rd)) }

// resolve fills in the branches.
func (a *fastAsm) resolve() {
	for _, f := range a.fixes {
		to, ok := a.labels[f.label]
		if !ok {
			panic("arm64: no label " + f.label)
		}
		off := int32(to-f.at) * 4
		switch f.kind {
		case fixB:
			a.w[f.at] |= uint32(off>>2) & 0x03FFFFFF
		case fixCond:
			a.w[f.at] |= (uint32(off>>2) & 0x7FFFF) << 5
		case fixADR:
			a.w[f.at] |= uint32(off&3)<<29 | (uint32(off>>2)&0x7FFFF)<<5
		}
	}
}

const sp = 31

func ldrImm(rt, rn, off int) uint32 {
	return 0xF9400000 | uint32(off/8)<<10 | uint32(rn)<<5 | uint32(rt)
}
func strImm(rt, rn, off int) uint32 {
	return 0xF9000000 | uint32(off/8)<<10 | uint32(rn)<<5 | uint32(rt)
}
func ldpImm(rt, rt2, rn, off int) uint32 {
	return 0xA9400000 | uint32(off/8&0x7F)<<15 | uint32(rt2)<<10 | uint32(rn)<<5 | uint32(rt)
}
func stpImm(rt, rt2, rn, off int) uint32 {
	return 0xA9000000 | uint32(off/8&0x7F)<<15 | uint32(rt2)<<10 | uint32(rn)<<5 | uint32(rt)
}
func addImm(rd, rn, imm int) uint32 { return 0x91000000 | uint32(imm)<<10 | uint32(rn)<<5 | uint32(rd) }
func subImm(rd, rn, imm int) uint32 { return 0xD1000000 | uint32(imm)<<10 | uint32(rn)<<5 | uint32(rd) }
func cmpImm(rn, imm int) uint32     { return 0xF100001F | uint32(imm)<<10 | uint32(rn)<<5 }
func lsrImm(rd, rn, s int) uint32   { return 0xD340FC00 | uint32(s)<<16 | uint32(rn)<<5 | uint32(rd) }
func orrReg(rd, rn, rm int) uint32  { return 0xAA000000 | uint32(rm)<<16 | uint32(rn)<<5 | uint32(rd) }
func bicReg(rd, rn, rm int) uint32  { return 0x8A200000 | uint32(rm)<<16 | uint32(rn)<<5 | uint32(rd) }
func movReg(rd, rm int) uint32      { return orrReg(rd, 31, rm) }
func ldtr(rt, rn int) uint32        { return 0xF8400800 | uint32(rn)<<5 | uint32(rt) }
func sttr(rt, rn int) uint32        { return 0xF8000800 | uint32(rn)<<5 | uint32(rt) }

// System registers for MRS and MSR: op0, op1, CRn, CRm and op2 in place.
func sysReg(op0, op1, crn, crm, op2 uint32) uint32 {
	return op0<<19 | op1<<16 | crn<<12 | crm<<8 | op2<<5
}

var (
	sysESR   = sysReg(3, 0, 5, 2, 0)
	sysELR   = sysReg(3, 0, 4, 0, 1)
	sysSPSR  = sysReg(3, 0, 4, 0, 0)
	sysTPIDR = sysReg(3, 0, 13, 0, 4)
)

func mrs(rt int, r uint32) uint32 { return 0xD5200000 | r | uint32(rt) }
func msr(r uint32, rt int) uint32 { return 0xD5000000 | r | uint32(rt) }

// ubfx rd, rn, #lsb, #width
func ubfx(rd, rn, lsb, width int) uint32 {
	return 0xD3400000 | uint32(lsb)<<16 | uint32(lsb+width-1)<<10 | uint32(rn)<<5 | uint32(rd)
}

// fastCode returns the fast path, to be put at VCPUFastOff of the vector
// page, and the offset of its fixup there.
func fastCode() (code []uint32, fixup int) {
	a := &fastAsm{labels: map[string]int{}}
	// The entry (from the lower-EL synchronous vector).
	a.emit(
		subImm(sp, sp, fastFrame),
		stpImm(0, 1, sp, 0),
		stpImm(2, 3, sp, 16),
		stpImm(4, 5, sp, 32),
		mrs(0, sysESR),
		ubfx(1, 0, 26, 6),
		cmpImm(1, ECSVC64),
	)
	a.bcond(condNE, "slow")
	a.emit(
		mrs(0, sysTPIDR),
		addImm(0, 0, FastOff), // x0: the area
		ldrImm(1, 0, FastEnabled),
	)
	a.cbz(1, "slow")
	for _, c := range []struct {
		nr int
		l  string
	}{
		{sysRtSigprocmask, "sigprocmask"},
		{sysGetpid, "getpid"}, {sysGettid, "gettid"},
		{sysGetuid, "getuid"}, {sysGeteuid, "geteuid"}, {sysGetgid, "getgid"}, {sysGetegid, "getegid"},
		{sysSetTIDAddress, "settid"},
	} {
		a.emit(cmpImm(8, c.nr))
		a.bcond(condEQ, c.l)
	}

	// Anything else: the old entry, with the registers as they were.
	a.label("slow")
	a.emit(
		ldpImm(0, 1, sp, 0),
		ldpImm(2, 3, sp, 16),
		ldpImm(4, 5, sp, 32),
		addImm(sp, sp, fastFrame),
	)
	a.ref(fixB, "stub", 0x14000000)

	for _, g := range []struct {
		l   string
		off int
	}{
		{"getpid", FastPID}, {"gettid", FastTID}, {"getuid", FastUID},
		{"geteuid", FastEUID}, {"getgid", FastGID}, {"getegid", FastEGID},
	} {
		a.label(g.l)
		a.emit(ldrImm(0, 0, g.off))
		a.b("done")
	}

	// set_tid_address(tidptr): the host takes the address after the run.
	a.label("settid")
	a.emit(
		ldrImm(1, sp, 0),
		strImm(1, 0, FastTIDAddr),
		MOVZ(1, 1, 0),
		strImm(1, 0, FastTIDSet),
		ldrImm(0, 0, FastTID),
	)
	a.b("done")

	// rt_sigprocmask(how, set, oldset, sigsetsize). Whatever the host must
	// see (EINVAL, a pointer to check, a pending signal that the new mask
	// lets through) goes the slow way. x0 is the area, x4 the old mask, x5
	// the new one, x3 a temporary.
	a.label("sigprocmask")
	a.emit(cmpImm(3, 8))
	a.bcond(condNE, "slow")
	a.emit(
		ldrImm(1, sp, 8), // set
		mrs(3, sysELR), strImm(3, sp, 48),
		mrs(3, sysSPSR), strImm(3, sp, 56),
		mrs(3, sysESR), strImm(3, sp, 64),
		ldrImm(4, 0, FastMask),
		movReg(5, 4),
	)
	a.cbz(1, "oldset")
	a.emit(lsrImm(3, 1, 48))
	a.cbnz(3, "slow")
	a.label("user")
	a.emit(ldtr(5, 1))
	a.emit(ldrImm(3, sp, 0), cmpImm(3, 0))
	a.bcond(condEQ, "block")
	a.emit(cmpImm(3, 1))
	a.bcond(condEQ, "unblock")
	a.emit(cmpImm(3, 2))
	a.bcond(condNE, "slow")
	a.b("masked")
	a.label("block")
	a.emit(orrReg(5, 5, 4))
	a.b("masked")
	a.label("unblock")
	a.emit(bicReg(5, 4, 5))
	a.label("masked")
	a.emit(
		MOVZ(3, 0x0100, 0), MOVK(3, 0x0004, 16), // SIGKILL, SIGSTOP
		bicReg(5, 5, 3),
		ldrImm(3, 0, FastPending),
		bicReg(3, 3, 5),
	)
	a.cbnz(3, "slow") // a pending signal that is no longer blocked
	a.label("oldset")
	a.cbz(2, "commit")
	a.emit(lsrImm(3, 2, 48))
	a.cbnz(3, "slow")
	a.emit(sttr(4, 2))
	a.label("userEnd")
	a.label("commit")
	a.emit(
		strImm(5, 0, FastMask),
		MOVZ(0, 0, 0),
		ldpImm(2, 3, sp, 16),
		ldpImm(4, 5, sp, 32),
	)

	// x0 is the result; x1 goes back, and so does SP. ELR is past the svc.
	a.label("done")
	a.emit(
		ldrImm(1, sp, 8),
		addImm(sp, sp, fastFrame),
		ERET,
	)

	// The fixup, from the current-EL synchronous vector: a fault between
	// user and userEnd becomes the system call as the old entry reports
	// it. Any other exception at EL1 goes to the host, as before.
	a.label("fixup")
	a.emit(0xA9BF07E0) // stp x0, x1, [sp, #-16]!
	a.emit(mrs(0, sysELR))
	a.adr(1, "user")
	a.emit(0xEB01001F) // cmp x0, x1
	a.bcond(condLO, "bad")
	a.adr(1, "userEnd")
	a.emit(0xEB01001F)
	a.bcond(condHS, "bad")
	a.emit(
		addImm(sp, sp, 16),
		ldrImm(0, sp, 48), msr(sysELR, 0),
		ldrImm(0, sp, 56), msr(sysSPSR, 0),
		ldrImm(0, sp, 64), msr(sysESR, 0),
	)
	a.b("slow")
	a.label("bad")
	a.emit(
		0xA8C107E0, // ldp x0, x1, [sp], #16
		HVC(VecCurSPxSync),
		ERET,
	)

	// The old entry, at VCPUStubOff of the page.
	a.labels["stub"] = (VCPUStubOff - VCPUFastOff) / 4
	a.resolve()
	return a.w, VCPUFastOff + 4*a.labels["fixup"]
}
