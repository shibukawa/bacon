package winstub

import (
	"fmt"
	"time"

	"golang.org/x/sys/windows"
)

// Stub is a stub process: an image started suspended, with ranges of its
// address space reserved as placeholders before the loader runs (so that
// nothing of Windows lands there), attached to a debug object of its own,
// and stopped at the loader's breakpoint. Its initial thread is the guest
// thread; the image's own code never runs.
type Stub struct {
	Proc   windows.Handle
	Thread windows.Handle
	PID    uint32
	TID    uint32
	Dbg    DebugObject

	stopped *Event // the event the thread is stopped at, if any
}

// Range is a range of addresses.
type Range struct{ Lo, Hi uint64 }

// ErrTaken says that a range to reserve was in use already in the new
// process (by its stack or PEB, which the kernel places at random): another
// process may do.
type ErrTaken struct {
	R   Range
	Err error
}

func (e *ErrTaken) Error() string {
	return fmt.Sprintf("winstub: %#x-%#x not free in the stub: %v", e.R.Lo, e.R.Hi, e.Err)
}

const startTimeout = 20 * time.Second

// StartStub starts exe as a stub with ranges reserved.
func StartStub(exe string, ranges []Range) (*Stub, error) {
	app, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return nil, err
	}
	cmd, err := windows.UTF16PtrFromString(`"` + exe + `" bacon-stub`)
	if err != nil {
		return nil, err
	}
	var si windows.StartupInfo
	si.Cb = uint32(windowsSizeofStartupInfo)
	var pi windows.ProcessInformation
	const flags = windows.CREATE_SUSPENDED | windows.CREATE_NO_WINDOW
	if err := windows.CreateProcess(app, cmd, nil, nil, false, flags, nil, nil, &si, &pi); err != nil {
		return nil, fmt.Errorf("winstub: CreateProcess %s: %w", exe, err)
	}
	s := &Stub{Proc: pi.Process, Thread: pi.Thread, PID: pi.ProcessId, TID: pi.ThreadId}
	fail := func(err error) (*Stub, error) {
		s.Kill()
		return nil, err
	}
	for _, r := range ranges {
		if err := Reserve(s.Proc, r.Lo, r.Hi-r.Lo); err != nil {
			return fail(&ErrTaken{r, err})
		}
	}
	if s.Dbg, err = NewDebugObject(); err != nil {
		return fail(err)
	}
	if err := s.Dbg.Attach(s.Proc); err != nil {
		return fail(err)
	}
	if err := ResumeThread(s.Thread); err != nil {
		return fail(err)
	}
	// The loader runs, and stops at its breakpoint for the debugger.
	deadline := time.Now().Add(startTimeout)
	for {
		ev, ok, err := s.Dbg.Wait(time.Until(deadline))
		if err != nil {
			return fail(err)
		}
		if !ok {
			return fail(fmt.Errorf("winstub: the stub did not reach its loader's breakpoint"))
		}
		switch {
		case ev.Exited():
			return fail(fmt.Errorf("winstub: the stub exited while starting"))
		case ev.IsException() && ev.TID == s.TID && ev.Code == StatusBreakpoint:
			s.stopped = &ev
			return s, nil
		}
		if err := s.Dbg.Continue(&ev); err != nil {
			return fail(err)
		}
	}
}

const windowsSizeofStartupInfo = 104 // STARTUPINFOW on 64-bit Windows

// Kill ends the stub.
func (s *Stub) Kill() {
	windows.TerminateProcess(s.Proc, 1)
	if s.Dbg != 0 {
		s.Dbg.Close()
	}
	windows.CloseHandle(s.Thread)
	windows.CloseHandle(s.Proc)
}

// Stopped returns the event the guest thread is stopped at, if it is.
func (s *Stub) Stopped() *Event { return s.stopped }

// Go lets the stopped guest thread go on (with the state set, if any).
func (s *Stub) Go() error {
	ev := s.stopped
	if ev == nil {
		return nil
	}
	s.stopped = nil
	return s.Dbg.Continue(ev)
}

// Next waits for the guest thread's next exception, letting other events
// go; it returns false on a timeout (negative: none).
func (s *Stub) Next(timeout time.Duration) (*Event, bool, error) {
	var deadline time.Time
	if timeout >= 0 {
		deadline = time.Now().Add(timeout)
	}
	for {
		t := time.Duration(-1)
		if timeout >= 0 {
			if t = time.Until(deadline); t < 0 {
				t = 0
			}
		}
		ev, ok, err := s.Dbg.Wait(t)
		if err != nil || !ok {
			return nil, false, err
		}
		if ev.Exited() {
			return nil, false, fmt.Errorf("winstub: the stub exited")
		}
		if ev.IsException() && ev.TID == s.TID {
			s.stopped = &ev
			return &ev, true, nil
		}
		if err := s.Dbg.Continue(&ev); err != nil {
			return nil, false, err
		}
	}
}

// Await waits for the guest thread's next exception, letting other events
// go, or for one of extra to be signaled, up to timeout (negative:
// forever). It returns the exception, or the index in extra of the handle
// signaled, or -1 on a timeout.
func (s *Stub) Await(timeout time.Duration, extra ...windows.Handle) (*Event, int, error) {
	hs := append([]windows.Handle{s.Dbg.Handle()}, extra...)
	var deadline time.Time
	if timeout >= 0 {
		deadline = time.Now().Add(timeout)
	}
	for {
		t := time.Duration(-1)
		if timeout >= 0 {
			if t = time.Until(deadline); t < 0 {
				t = 0
			}
		}
		i, err := WaitAny(hs, t)
		if err != nil {
			return nil, -1, err
		}
		if i < 0 {
			return nil, -1, nil
		}
		if i > 0 {
			return nil, i - 1, nil
		}
		// The object can be signaled without an event (once, after the
		// last was taken).
		ev, ok, err := s.Dbg.Wait(0)
		if err != nil {
			return nil, -1, err
		}
		if !ok {
			continue
		}
		if ev.Exited() {
			return nil, -1, fmt.Errorf("winstub: the stub exited")
		}
		if ev.IsException() && ev.TID == s.TID {
			s.stopped = &ev
			return &ev, -1, nil
		}
		if err := s.Dbg.Continue(&ev); err != nil {
			return nil, -1, err
		}
	}
}

// Duplicate makes a handle of proc's for h, with the same access.
func (s *Stub) Duplicate(h windows.Handle) (windows.Handle, error) {
	var d windows.Handle
	if err := windows.DuplicateHandle(windows.CurrentProcess(), h, s.Proc, &d, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return 0, fmt.Errorf("DuplicateHandle: %w", err)
	}
	return d, nil
}
