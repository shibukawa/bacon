package main

import (
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func init() { checks["signalfd"] = checkSignalfd }

func blockSignal(sig unix.Signal) {
	var set unix.Sigset_t
	set.Val[0] = 1 << (uint(sig) - 1)
	must(unix.PthreadSigmask(unix.SIG_BLOCK, &set, nil))
}

func newSignalfd(sig unix.Signal) int {
	mask := uint64(1) << (uint(sig) - 1)
	fd, _, e := unix.Syscall6(unix.SYS_SIGNALFD4, ^uintptr(0), uintptr(unsafe.Pointer(&mask)), 8, unix.SFD_CLOEXEC, 0, 0)
	if e != 0 {
		panic(e)
	}
	return int(fd)
}

// checkSignalfd waits for signals with signalfd: in epoll, for a signal that
// another thread has pending, and in read, for one sent to the reader.
func checkSignalfd() {
	// T blocks SIGUSR1 and sleeps; W waits in epoll for it to be pending.
	tid := make(chan int)
	release := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		blockSignal(unix.SIGUSR1)
		tid <- unix.Gettid()
		<-release
		// Take the signal, so that the process can end.
		fd := newSignalfd(unix.SIGUSR1)
		buf := make([]byte, 128)
		unix.Read(fd, buf)
		unix.Close(fd)
		release <- struct{}{}
	}()
	t := <-tid
	woke := make(chan time.Duration, 1)
	ready := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		blockSignal(unix.SIGUSR1)
		fd := newSignalfd(unix.SIGUSR1)
		ep, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
		must(err)
		must(unix.EpollCtl(ep, unix.EPOLL_CTL_ADD, fd, &unix.EpollEvent{Events: unix.EPOLLIN, Fd: int32(fd)}))
		close(ready)
		start := time.Now()
		evs := make([]unix.EpollEvent, 1)
		n, err := unix.EpollWait(ep, evs, 5000)
		check(err == nil && n == 1, "epoll_wait on a signalfd: %d %v", n, err)
		woke <- time.Since(start)
	}()
	<-ready
	time.Sleep(50 * time.Millisecond) // W is in epoll_wait
	sent := time.Now()
	must(unix.Tgkill(unix.Getpid(), t, unix.SIGUSR1))
	d := <-woke
	check(d < 5*time.Second, "epoll_wait did not see the signal")
	check(time.Since(sent) < 100*time.Millisecond, "epoll_wait woke %v after the signal", time.Since(sent))
	release <- struct{}{}
	<-release

	// R blocks in read; the signal comes to it.
	got := make(chan error, 1)
	tid2 := make(chan int)
	go func() {
		runtime.LockOSThread()
		blockSignal(unix.SIGUSR2)
		fd := newSignalfd(unix.SIGUSR2)
		tid2 <- unix.Gettid()
		buf := make([]byte, 128)
		n, err := unix.Read(fd, buf)
		if err == nil && (n != 128 || buf[0] != byte(unix.SIGUSR2)) {
			err = unix.EINVAL
		}
		got <- err
	}()
	r := <-tid2
	time.Sleep(50 * time.Millisecond)
	must(unix.Tgkill(unix.Getpid(), r, unix.SIGUSR2))
	select {
	case err := <-got:
		check(err == nil, "read of a signalfd: %v", err)
	case <-time.After(5 * time.Second):
		check(false, "read of a signalfd did not return")
	}
}
