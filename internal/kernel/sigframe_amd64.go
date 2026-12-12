//go:build windows && amd64

package kernel

import (
	"encoding/binary"

	. "github.com/shibukawa/tct/internal/linux"
	"github.com/shibukawa/tct/internal/vm"
)

// SigtrampVA is where the shared rt_sigreturn trampoline is mapped
// (used when a handler is installed without SA_RESTORER).
const SigtrampVA = 0x0000_7FFF_FFFF_8000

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
// The fxsave area lives above the frame and is pointed to by sc.fpstate.
const (
	fPretcode  = 0
	fUCFlags   = 8
	fUCStack   = 24
	fMcontext  = 48
	fSigmask   = 304
	fInfo      = 312
	frameSize  = fInfo + 128
	fpSize     = 512
	redZone    = 128
	ucFPXState = 0 // no XSAVE area is provided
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

func putFxsave(b []byte, r *vm.Regs) {
	le := binary.LittleEndian
	le.PutUint16(b[0:], uint16(r.FpCS[0]))       // FCW
	le.PutUint16(b[2:], uint16(r.FpCS[0]>>16))   // FSW
	b[4] = byte(r.FpCS[0] >> 32)                 // abridged FTW
	le.PutUint16(b[6:], uint16(r.FpCS[0]>>48))   // FOP
	le.PutUint64(b[8:], r.FpCS[1])               // FIP
	le.PutUint64(b[16:], r.XmmCS[0])             // FDP
	le.PutUint32(b[24:], uint32(r.XmmCS[1]))     // MXCSR
	le.PutUint32(b[28:], uint32(r.XmmCS[1]>>32)) // MXCSR_MASK
	for i := 0; i < 8; i++ {
		le.PutUint64(b[32+16*i:], r.ST[i][0])
		le.PutUint64(b[32+16*i+8:], r.ST[i][1])
	}
	for i := 0; i < 16; i++ {
		le.PutUint64(b[160+16*i:], r.XMM[i][0])
		le.PutUint64(b[160+16*i+8:], r.XMM[i][1])
	}
}

func getFxsave(b []byte, r *vm.Regs) {
	le := binary.LittleEndian
	r.FpCS[0] = uint64(le.Uint16(b[0:])) | uint64(le.Uint16(b[2:]))<<16 | uint64(b[4])<<32 | uint64(le.Uint16(b[6:]))<<48
	r.FpCS[1] = le.Uint64(b[8:])
	r.XmmCS[0] = le.Uint64(b[16:])
	mask := le.Uint32(b[28:])
	if mask == 0 {
		mask = 0xFFFF
	}
	r.XmmCS[1] = uint64(le.Uint32(b[24:])&mask) | uint64(mask)<<32
	for i := 0; i < 8; i++ {
		r.ST[i] = [2]uint64{le.Uint64(b[32+16*i:]), le.Uint64(b[32+16*i+8:])}
	}
	for i := 0; i < 16; i++ {
		r.XMM[i] = [2]uint64{le.Uint64(b[160+16*i:]), le.Uint64(b[160+16*i+8:])}
	}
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
	fpAddr := (sp - fpSize) &^ 63
	frameAddr := ((fpAddr - frameSize) &^ 15) - 8 // as if pushed by a call

	le := binary.LittleEndian
	fp := make([]byte, fpSize)
	putFxsave(fp, &r)
	frame := make([]byte, frameSize)
	restorer := uint64(SigtrampVA)
	if act.Flags&SA_RESTORER != 0 && act.Restorer != 0 {
		restorer = act.Restorer
	}
	le.PutUint64(frame[fPretcode:], restorer)
	le.PutUint64(frame[fUCFlags:], ucFPXState)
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
		fp := make([]byte, fpSize)
		if err := t.P.MM.CopyIn(fpAddr, fp); err == nil {
			getFxsave(fp, &r)
		}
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
