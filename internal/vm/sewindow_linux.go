package vm

// Host windows (GPU memory) in the stubs of the backends without a
// hypervisor. A window is a file of its own, made long after most stubs
// started, so a stub gets its descriptor over a Unix socket each time it maps
// a piece of it, and closes it again: the mapping holds the memory, and goes
// with the guest's page tables like any other.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

// seWindows is the socket over which the stubs of a machine get windows. They
// all have its receiving end, and one at a time has something to receive.
type seWindows struct {
	mu         sync.Mutex
	send, recv *os.File
}

func newSEWindows() (*seWindows, error) {
	p, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("vm: socket for the stubs: %w", err)
	}
	return &seWindows{send: os.NewFile(uintptr(p[0]), "windows"), recv: os.NewFile(uintptr(p[1]), "windows")}, nil
}

func (w *seWindows) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.send.Close()
	w.recv.Close()
}

// windowStub is a stub that can map windows.
type windowStub interface {
	// sys makes the stub execute a system call.
	sys(nr uint64, args ...uint64) (uint64, error)
	// message puts what msg returns for its address into memory of the
	// stub, size bytes that it can write; done gives the memory back.
	message(size int, msg func(addr uint64) []byte) (addr uint64, done func() error, err error)
}

// The message to receive a descriptor with: a struct msghdr without data,
// then room for the control message.
const (
	msghdrSize  = 56
	msgCtlSize  = 24 // CMSG_SPACE(4)
	seMsgLen    = msghdrSize + msgCtlSize
	msgCtlOff   = 32 // msg_control in msghdr
	msgCtlLenOf = 40 // msg_controllen
)

func recvHeader(addr uint64) []byte {
	b := make([]byte, seMsgLen)
	binary.LittleEndian.PutUint64(b[msgCtlOff:], addr+msghdrSize)
	binary.LittleEndian.PutUint64(b[msgCtlLenOf:], msgCtlSize)
	return b
}

// mapWindow maps [lo, hi) of the stub s from the window that has the guest
// physical address pa at lo.
//
// A systrap stub shares the message with the guest's code, which can spoil
// it, and can falsify results. It cannot make the stub map anything else: the
// system calls are bacon's, the descriptor is seFDWindow or the stub has none
// there, and what it left in the socket is taken out before another receives.
func (sh seShared) mapWindow(s windowStub, m *PhysMem, lo, hi, pa, prot uint64) (err error) {
	addr, done, err := s.message(seMsgLen, recvHeader)
	if err != nil {
		return err
	}
	defer func() {
		if e := done(); err == nil {
			err = e
		}
	}()
	w := sh.win
	w.mu.Lock()
	defer w.mu.Unlock()
	off, err := m.sendWindow(w.send, pa)
	if err != nil {
		return err
	}
	defer func() {
		if w.drain() && err == nil {
			err = errors.New("the stub did not take the window")
		}
	}()
	if _, err := s.sys(unix.SYS_RECVMSG, seFDRecv, addr, unix.MSG_DONTWAIT|unix.MSG_CMSG_CLOEXEC); err != nil {
		return fmt.Errorf("receive a window: %w", err)
	}
	r, err := s.sys(unix.SYS_MMAP, lo, hi-lo, prot, unix.MAP_SHARED|unix.MAP_FIXED, seFDWindow, off)
	if _, e := s.sys(unix.SYS_CLOSE, seFDWindow); err == nil {
		err = e
	}
	if err == nil && r != lo {
		err = fmt.Errorf("mapped at %#x, not %#x", r, lo)
	}
	return err
}

// sendWindow sends the file of the window at pa to sock and returns where in
// the file pa is. The window's lock keeps the file open meanwhile.
func (m *PhysMem) sendWindow(sock *os.File, pa uint64) (uint64, error) {
	t := &m.windows
	t.mu.RLock()
	defer t.mu.RUnlock()
	for _, w := range t.list {
		if pa >= w.PA && pa < w.PA+w.Size && !w.revoked && w.file != nil {
			err := unix.Sendmsg(int(sock.Fd()), []byte{0}, unix.UnixRights(int(w.file.Fd())), nil, unix.MSG_DONTWAIT|unix.MSG_NOSIGNAL)
			if err != nil {
				return 0, fmt.Errorf("send a window: %w", err)
			}
			return uint64(w.fileOff) + pa - w.PA, nil
		}
	}
	return 0, fmt.Errorf("no window at PA %#x", pa)
}

// drain takes what a stub did not receive and reports whether there was any.
func (w *seWindows) drain() bool {
	left := false
	for {
		oob := make([]byte, msgCtlSize)
		_, n, _, _, err := unix.Recvmsg(int(w.recv.Fd()), nil, oob, unix.MSG_DONTWAIT|unix.MSG_CMSG_CLOEXEC)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return left // EAGAIN: empty
		}
		left = true
		cs, _ := unix.ParseSocketControlMessage(oob[:n])
		for _, c := range cs {
			fds, _ := unix.ParseUnixRights(&c)
			for _, fd := range fds {
				unix.Close(fd)
			}
		}
	}
}

// ptraceMessage is windowStub.message for a traced stub: a page that it maps
// for the moment, written through ptrace.
func ptraceMessage(pid int, s windowStub, msg func(addr uint64) []byte) (uint64, func() error, error) {
	addr, err := s.sys(unix.SYS_MMAP, 0, pageSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS, ^uint64(0), 0)
	if err != nil {
		return 0, nil, fmt.Errorf("memory for a message: %w", err)
	}
	done := func() error {
		_, err := s.sys(unix.SYS_MUNMAP, addr, pageSize)
		return err
	}
	b := msg(addr)
	for i := 0; i+8 <= len(b); i += 8 {
		word := binary.LittleEndian.Uint64(b[i:])
		if _, _, e := unix.RawSyscall6(unix.SYS_PTRACE, unix.PTRACE_POKEDATA, uintptr(pid), uintptr(addr)+uintptr(i), uintptr(word), 0, 0); e != 0 {
			done()
			return 0, nil, fmt.Errorf("write a message: %w", e)
		}
	}
	return addr, done, nil
}
