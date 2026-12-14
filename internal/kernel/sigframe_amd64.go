package kernel

import (
	"encoding/binary"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vm"
)

// sigtrampCode is "mov eax, __NR_rt_sigreturn; syscall".
func sigtrampCode() []byte {
	return []byte{0xB8, byte(SYS_RT_SIGRETURN), 0, 0, 0, 0x0F, 0x05}
}

// struct rt_sigframe (x86_64):
//
//	char *pretcode;          // 0
//	struct ucontext uc;      // 8: flags, link, stack_t(24), sigcontext(256), sigmask(8)
//	struct siginfo info;     // 312
//
// The floating point state lives above the frame and is pointed to by
// sc.fpstate (see fpFrame).
const (
	fPretcode  = 0
	fUCFlags   = 8
	fUCStack   = 24
	fMcontext  = 48
	fSigmask   = 304
	fInfo      = 312
	frameSize  = fInfo + 128
	redZone    = 128
	ucFPXState = 1 // UC_FP_XSTATE
)

// sigcontext register order: r8..r15, rdi, rsi, rbp, rbx, rdx, rax, rcx,
// rsp, rip, eflags, then cs/gs/fs/ss, err, trapno, oldmask, cr2, fpstate.
var scOrder = []int{vm.R8, vm.R9, vm.R10, vm.R11, vm.R12, vm.R13, vm.R14, vm.R15,
	vm.RDI, vm.RSI, vm.RBP, vm.RBX, vm.RDX, vm.RAX, vm.RCX, vm.RSP}

const (
	scRIP     = fMcontext + 16*8
	scEFLAGS  = scRIP + 8
	scSegs    = scEFLAGS + 8 // cs, gs, fs, ss (u16 each)
	scErr     = scSegs + 8
	scTrapno  = scErr + 8
	scOldmask = scTrapno + 8
	scCR2     = scOldmask + 8
	scFpstate = scCR2 + 8
)

// With AVX the area is an XSAVE image. struct _fpx_sw_bytes in its unused
// bytes says so, and a second magic number follows it.
const (
	swMagic1    = 464
	swExtSize   = 468
	swXfeatures = 472
	swXsize     = 480
	fpMagic1    = 0x46505853
	fpMagic2    = 0x46505845
	xfeatures   = 7 // x87, SSE, AVX
	fpExtSize   = vm.XsaveSize + 4
)

// fpFrame returns the floating point state for a signal frame, and the
// ucontext flags that describe it.
func fpFrame(r *vm.Regs, avx bool) ([]byte, uint64) {
	if !avx {
		b := make([]byte, vm.FxsaveSize)
		r.PutFxsave(b)
		return b, 0
	}
	le := binary.LittleEndian
	b := make([]byte, fpExtSize)
	r.PutXsave(b)
	le.PutUint32(b[swMagic1:], fpMagic1)
	le.PutUint32(b[swExtSize:], fpExtSize)
	le.PutUint64(b[swXfeatures:], xfeatures)
	le.PutUint32(b[swXsize:], vm.XsaveSize)
	le.PutUint32(b[vm.XsaveSize:], fpMagic2)
	return b, ucFPXState
}

// getFPFrame reads the state back. Like Linux it accepts a frame without the
// XSAVE part, e.g. one copied by a program that does not know of it.
func getFPFrame(r *vm.Regs, avx bool, read func(b []byte) error) error {
	b := make([]byte, fpExtSize)
	if err := read(b[:vm.FxsaveSize]); err != nil {
		return err
	}
	le := binary.LittleEndian
	if avx && le.Uint32(b[swMagic1:]) == fpMagic1 && le.Uint32(b[swExtSize:]) == fpExtSize &&
		le.Uint32(b[swXsize:]) == vm.XsaveSize && read(b) == nil && le.Uint32(b[vm.XsaveSize:]) == fpMagic2 {
		r.GetXsave(b)
		return nil
	}
	r.GetFxsave(b)
	r.YMMH = [16][2]uint64{}
	return nil
}

func (t *Thread) setupFrame(si SigInfo, act SigAction) error {
	var r vm.Regs
	if err := t.vcpu.GetRegs(&r); err != nil {
		return err
	}
	sp := r.Sp() - redZone
	onStack := t.altSize != 0 && r.Sp() > t.altSP && r.Sp() <= t.altSP+t.altSize
	if act.Flags&SA_ONSTACK != 0 && t.altSize != 0 && t.altFlags&SS_DISABLE == 0 && !onStack {
		sp = t.altSP + t.altSize
	}
	fp, ucFlags := fpFrame(&r, t.vcpu.HasAVX())
	fpAddr := (sp - uint64(len(fp))) &^ 63
	frameAddr := ((fpAddr - frameSize) &^ 15) - 8 // as if pushed by a call

	le := binary.LittleEndian
	frame := make([]byte, frameSize)
	restorer := t.P.k.sigreturnVA(t.P.MM)
	if act.Flags&SA_RESTORER != 0 && act.Restorer != 0 {
		restorer = act.Restorer
	}
	le.PutUint64(frame[fPretcode:], restorer)
	le.PutUint64(frame[fUCFlags:], ucFlags)
	le.PutUint64(frame[fUCStack:], t.altSP)
	flags := uint32(0)
	if t.altSize == 0 || t.altFlags&SS_DISABLE != 0 {
		flags = SS_DISABLE
	} else if onStack {
		flags = SS_ONSTACK
	}
	le.PutUint32(frame[fUCStack+8:], flags)
	le.PutUint64(frame[fUCStack+16:], t.altSize)
	for i, g := range scOrder {
		le.PutUint64(frame[fMcontext+8*i:], r.GPR[g])
	}
	le.PutUint64(frame[scRIP:], r.RIP)
	le.PutUint64(frame[scEFLAGS:], r.RFLAGS)
	le.PutUint16(frame[scSegs:], 0x33)   // cs
	le.PutUint16(frame[scSegs+6:], 0x2B) // ss
	if si.Sync {
		vector, errcode := t.exc.Exception()
		le.PutUint64(frame[scErr:], uint64(errcode))
		le.PutUint64(frame[scTrapno:], uint64(vector))
	}
	le.PutUint64(frame[scCR2:], si.Addr)
	le.PutUint64(frame[scFpstate:], fpAddr)
	oldMask := t.sigmask.Load()
	if t.hasSaved {
		oldMask = t.savedMask
		t.hasSaved = false
	}
	le.PutUint64(frame[scOldmask:], oldMask)
	le.PutUint64(frame[fSigmask:], oldMask)
	copy(frame[fInfo:], si.bytes())

	as := t.P.MM
	if err := as.CopyOut(fpAddr, fp); err != nil {
		return err
	}
	if err := as.CopyOut(frameAddr, frame); err != nil {
		return err
	}
	r.GPR[vm.RDI] = uint64(si.Signo)
	r.GPR[vm.RSI] = frameAddr + fInfo
	r.GPR[vm.RDX] = frameAddr + fUCFlags
	r.GPR[vm.RAX] = 0
	r.SetSp(frameAddr)
	r.RIP = act.Handler
	r.RFLAGS &^= 1<<8 | 1<<10 // TF, DF
	newMask := oldMask | act.Mask
	if act.Flags&SA_NODEFER == 0 {
		newMask |= sigBit(si.Signo)
	}
	t.sigmask.Store(newMask &^ unblockable)
	return t.vcpu.SetRegs(&r)
}

// Flags user code may change through sigreturn (Linux FIX_EFLAGS).
const fixEflags = 0x1 | 0x4 | 0x10 | 0x40 | 0x80 | 0x100 | 0x400 | 0x800 | 0x10000 | 0x40000

func (t *Thread) sysRtSigreturn() uint64 {
	usp, _ := t.vcpu.UserSP()
	frameAddr := usp - 8 // "ret" popped pretcode
	frame := make([]byte, frameSize)
	if err := t.P.MM.CopyIn(frameAddr, frame); err != nil {
		t.forceSignal(SigInfo{Signo: SIGSEGV, Code: SI_KERNEL})
		return 0
	}
	le := binary.LittleEndian
	var cur vm.Regs
	t.vcpu.GetRegs(&cur)
	r := cur
	for i, g := range scOrder {
		r.GPR[g] = le.Uint64(frame[fMcontext+8*i:])
	}
	r.RIP = le.Uint64(frame[scRIP:])
	r.RFLAGS = cur.RFLAGS&^fixEflags | le.Uint64(frame[scEFLAGS:])&fixEflags
	if fpAddr := le.Uint64(frame[scFpstate:]); fpAddr != 0 {
		getFPFrame(&r, t.vcpu.HasAVX(), func(b []byte) error { return t.P.MM.CopyIn(fpAddr, b) })
	}
	t.sigmask.Store(le.Uint64(frame[fSigmask:]) &^ unblockable)
	ss := le.Uint64(frame[fUCStack:])
	fl := int(le.Uint32(frame[fUCStack+8:]))
	sz := le.Uint64(frame[fUCStack+16:])
	if fl&SS_DISABLE == 0 && sz != 0 {
		t.altSP, t.altSize, t.altFlags = ss, sz, 0
	}
	t.vcpu.SetRegs(&r)
	t.regsSet = true
	return 0
}
