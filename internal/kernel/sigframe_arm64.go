//go:build windows && arm64

package kernel

import (
	"encoding/binary"

	"github.com/shibukawa/tct/internal/arm64"
	. "github.com/shibukawa/tct/internal/linux"
	"github.com/shibukawa/tct/internal/vm"
)

// SigtrampVA is where the shared rt_sigreturn trampoline is mapped.
const SigtrampVA = 0x0000_FFFF_FFFF_8000

// sigtrampCode is "mov x8, #__NR_rt_sigreturn; svc #0".
func sigtrampCode() []byte {
	return arm64.Words(arm64.MOVZ(8, SYS_RT_SIGRETURN, 0), arm64.SVC(0))
}

// Signal frame layout (arm64 struct rt_sigframe).
const (
	frameInfo   = 0
	frameUC     = 128
	ucStack     = frameUC + 16
	ucSigmask   = frameUC + 40
	ucMcontext  = frameUC + 176
	mcFault     = ucMcontext
	mcRegs      = ucMcontext + 8
	mcSP        = ucMcontext + 256
	mcPC        = ucMcontext + 264
	mcPstate    = ucMcontext + 272
	mcReserved  = ucMcontext + 288
	frameSize   = mcReserved + 4096
	fpsimdMagic = 0x46508001
	fpsimdSize  = 528
)

func (t *Thread) setupFrame(si SigInfo, act SigAction) error {
	var r vm.Regs
	if err := t.vcpu.GetRegs(&r); err != nil {
		return err
	}
	sp := r.SP
	onStack := t.altSize != 0 && sp > t.altSP && sp <= t.altSP+t.altSize
	if act.Flags&SA_ONSTACK != 0 && t.altSize != 0 && t.altFlags&SS_DISABLE == 0 && !onStack {
		sp = t.altSP + t.altSize
	}
	sp = (sp - 16) &^ 15 // frame record
	record := sp
	sp = (sp - frameSize) &^ 15
	frame := make([]byte, frameSize)
	copy(frame[frameInfo:], si.bytes())
	le := binary.LittleEndian
	le.PutUint64(frame[ucStack:], t.altSP)
	flags := uint32(0)
	if t.altSize == 0 || t.altFlags&SS_DISABLE != 0 {
		flags = SS_DISABLE
	} else if onStack {
		flags = SS_ONSTACK
	}
	le.PutUint32(frame[ucStack+8:], flags)
	le.PutUint64(frame[ucStack+16:], t.altSize)
	oldMask := t.sigmask.Load()
	if t.hasSaved {
		oldMask = t.savedMask
		t.hasSaved = false
	}
	le.PutUint64(frame[ucSigmask:], oldMask)
	le.PutUint64(frame[mcFault:], si.Addr)
	for i := 0; i < 31; i++ {
		le.PutUint64(frame[mcRegs+8*i:], r.X[i])
	}
	le.PutUint64(frame[mcSP:], r.SP)
	le.PutUint64(frame[mcPC:], r.PC)
	le.PutUint64(frame[mcPstate:], r.PSTATE)
	fp := frame[mcReserved:]
	le.PutUint32(fp[0:], fpsimdMagic)
	le.PutUint32(fp[4:], fpsimdSize)
	le.PutUint32(fp[8:], uint32(r.FPSR))
	le.PutUint32(fp[12:], uint32(r.FPCR))
	for i := 0; i < 32; i++ {
		le.PutUint64(fp[16+16*i:], r.V[i][0])
		le.PutUint64(fp[16+16*i+8:], r.V[i][1])
	}
	// Terminator (zero) follows at fpsimdSize; frame is zeroed already.
	var rec [16]byte
	le.PutUint64(rec[0:], r.X[29])
	le.PutUint64(rec[8:], r.X[30])
	as := t.P.MM
	if err := as.CopyOut(sp, frame); err != nil {
		return err
	}
	if err := as.CopyOut(record, rec[:]); err != nil {
		return err
	}
	restorer := uint64(SigtrampVA)
	if act.Flags&SA_RESTORER != 0 && act.Restorer != 0 {
		restorer = act.Restorer
	}
	r.X[0] = uint64(si.Signo)
	r.X[1] = sp + frameInfo
	r.X[2] = sp + frameUC
	r.X[29] = record
	r.X[30] = restorer
	r.SP = sp
	r.PC = act.Handler
	r.PSTATE &^= 1 << 21 // clear SS
	newMask := oldMask | act.Mask
	if act.Flags&SA_NODEFER == 0 {
		newMask |= sigBit(si.Signo)
	}
	t.sigmask.Store(newMask &^ unblockable)
	if err := t.vcpu.SetRegs(&r); err != nil {
		return err
	}
	return nil
}

func (t *Thread) sysRtSigreturn() uint64 {
	usp, _ := t.vcpu.UserSP()
	frame := make([]byte, frameSize)
	if err := t.P.MM.CopyIn(usp, frame); err != nil {
		t.forceSignal(SigInfo{Signo: SIGSEGV, Code: SI_KERNEL})
		return 0
	}
	le := binary.LittleEndian
	var r vm.Regs
	for i := 0; i < 31; i++ {
		r.X[i] = le.Uint64(frame[mcRegs+8*i:])
	}
	r.SP = le.Uint64(frame[mcSP:])
	r.PC = le.Uint64(frame[mcPC:])
	r.PSTATE = le.Uint64(frame[mcPstate:]) & 0xF0000000 // NZCV only, EL0t
	var cur vm.Regs
	t.vcpu.GetRegs(&cur)
	r.TPIDR = cur.TPIDR
	fp := frame[mcReserved:]
	if le.Uint32(fp[0:]) == fpsimdMagic {
		r.FPSR = uint64(le.Uint32(fp[8:]))
		r.FPCR = uint64(le.Uint32(fp[12:]))
		for i := 0; i < 32; i++ {
			r.V[i][0] = le.Uint64(fp[16+16*i:])
			r.V[i][1] = le.Uint64(fp[16+16*i+8:])
		}
	} else {
		r.V, r.FPSR, r.FPCR = cur.V, cur.FPSR, cur.FPCR
	}
	t.sigmask.Store(le.Uint64(frame[ucSigmask:]) &^ unblockable)
	ss := le.Uint64(frame[ucStack:])
	sz := le.Uint64(frame[ucStack+16:])
	fl := int(le.Uint32(frame[ucStack+8:]))
	if fl&SS_DISABLE == 0 && sz != 0 {
		t.altSP, t.altSize, t.altFlags = ss, sz, 0
	}
	t.vcpu.SetRegs(&r)
	t.regsSet = true
	return 0
}
