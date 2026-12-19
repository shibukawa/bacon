//go:build darwin && arm64

package mach

import (
	"encoding/binary"
	"fmt"
	"syscall"
	"time"
	"unsafe"
)

// Exception is one exception message of behavior EXCEPTION_STATE or
// EXCEPTION_STATE_IDENTITY, with MACH_EXCEPTION_CODES and the thread state
// flavor (ARM_THREAD_STATE64).
type Exception struct {
	buf   [8192]byte
	reply [4096]byte
	off   int // of the state in buf

	Type  uint32 // ExcBadAccess, ...
	Code  [2]uint64
	State *ThreadState // points into the message; edit it to reply

	// With EXCEPTION_STATE_IDENTITY: send rights to the thread and its
	// task, which the receiver must Deallocate.
	Thread, Task Port
}

// BehaviorStateIdentity is EXCEPTION_STATE_IDENTITY.
const BehaviorStateIdentity = 3

// Layout of mach_exception_raise_state (id 2406) and
// mach_exception_raise_state_identity (2407), and of their replies (+100),
// packed to 4 bytes. The identity one has a body and two port descriptors
// (28 bytes) after the header.
const (
	excID         = 2406
	excIdentityID = 2407
	offExc        = 32 // after the header (24) and NDR (8)
	offCode       = 40
	offStateCnt   = 60
	offState      = 64
	identityShift = 4 + 2*12
	replyOffRet   = 32
	replyOffFlav  = 36
	replyOffCnt   = 40
	replyOffSt    = 44
)

// Receive waits for a message on port. timeoutMS < 0 waits forever. It
// returns the message's ID; only for an exception (IsException) are the
// fields set.
func (e *Exception) Receive(port Port, timeoutMS int) (int32, error) {
	if _, err := Receive(e.buf[:], port, timeoutMS); err != nil {
		return 0, err
	}
	h := (*Header)(unsafe.Pointer(&e.buf[0]))
	sh := 0
	switch h.ID {
	case excID:
		e.Thread, e.Task = 0, 0
	case excIdentityID:
		sh = identityShift
		le := binary.LittleEndian
		e.Thread, e.Task = le.Uint32(e.buf[28:]), le.Uint32(e.buf[40:])
	default:
		return h.ID, nil
	}
	le := binary.LittleEndian
	e.Type = le.Uint32(e.buf[sh+offExc:])
	e.Code[0] = le.Uint64(e.buf[sh+offCode:])
	e.Code[1] = le.Uint64(e.buf[sh+offCode+8:])
	if n := le.Uint32(e.buf[sh+offStateCnt:]); n != threadStateCount {
		return 0, fmt.Errorf("mach: exception state of %d words", n)
	}
	e.off = sh + offState
	e.State = (*ThreadState)(unsafe.Pointer(&e.buf[e.off]))
	return h.ID, nil
}

// IsException reports whether a message ID is that of an exception.
func IsException(id int32) bool { return id == excID || id == excIdentityID }

// Reply lets the thread continue with e.State.
func (e *Exception) Reply() error {
	h := (*Header)(unsafe.Pointer(&e.buf[0]))
	r := (*Header)(unsafe.Pointer(&e.reply[0]))
	*r = Header{
		Bits:   h.Bits & 0x1F, // MACH_MSGH_BITS_REMOTE: the send-once right
		Remote: h.Remote,
		ID:     h.ID + 100,
	}
	le := binary.LittleEndian
	copy(e.reply[24:32], e.buf[24:32]) // NDR
	le.PutUint32(e.reply[replyOffRet:], 0)
	le.PutUint32(e.reply[replyOffFlav:], FlavorThread)
	le.PutUint32(e.reply[replyOffCnt:], threadStateCount)
	copy(e.reply[replyOffSt:], e.buf[e.off:e.off+4*int(threadStateCount)])
	r.Size = uint32(replyOffSt + 4*threadStateCount)
	return Send(e.reply[:])
}

// Stub is a process that runs guest code (tools/darwin/bacon-stub.c).
type Stub struct {
	Task Port
	PID  int
	boot Port // the stub ends when it dies (when bacon does, too)
}

// StartStub starts the stub at path and receives its task port.
func StartStub(path string) (*Stub, error) {
	boot, err := NewReceivePort()
	if err != nil {
		return nil, err
	}
	pid, err := Spawn(path, []string{path}, boot)
	if err != nil {
		DestroyPort(boot)
		return nil, err
	}
	fail := func(err error) (*Stub, error) {
		syscall.Kill(pid, syscall.SIGKILL)
		reap(pid)
		DestroyPort(boot)
		return nil, err
	}
	var buf [1024]byte
	deadline := time.Now().Add(10 * time.Second)
	for {
		left := int(time.Until(deadline) / time.Millisecond)
		if left <= 0 {
			return fail(fmt.Errorf("stub %s did not report", path))
		}
		if _, err := Receive(buf[:], boot, left); err != nil {
			if err == ErrTimedOut {
				continue
			}
			return fail(err)
		}
		h := (*Header)(unsafe.Pointer(&buf[0]))
		if h.ID == 0x0BAC0 {
			// body (4), then the port descriptor: name first.
			task := binary.LittleEndian.Uint32(buf[28:])
			return &Stub{Task: task, PID: pid, boot: boot}, nil
		}
		// The port is the stub's bootstrap port, and so where libSystem
		// sends its requests to launchd (sandbox_init makes one): they
		// fail, for the stub needs no services.
		Destroy(buf[:])
	}
}

// Kill ends the stub.
func (s *Stub) Kill() {
	syscall.Kill(s.PID, syscall.SIGKILL)
	reap(s.PID)
	Deallocate(s.Task)
	DestroyPort(s.boot)
}

func reap(pid int) {
	var ws syscall.WaitStatus
	syscall.Wait4(pid, &ws, 0, nil)
}
