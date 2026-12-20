package kernel

import (
	"encoding/binary"
	"testing"
	"time"
)

// A file that becomes ready right after it is added to an epoll must wake the
// epoll's waiters: nginx adds each accepted connection and waits at once, and
// a wakeup lost there cost every new connection the 250 ms that epoll_wait
// sleeps before it looks again.
func TestEpollWakesForReadinessRightAfterAdd(t *testing.T) {
	for range 100 {
		e := &epollFile{items: map[*File]map[int]*epollItem{}, kick: make(chan struct{}, 1)}
		efd := &eventFD{}
		f := NewFile(efd, nil, 0, "anon_inode:[eventfd]")
		woken := make(chan struct{}, 1)
		e.q.Subscribe(woken)
		it := &epollItem{f: f, fd: 3, events: EPOLLIN | EPOLLET,
			ch: make(chan struct{}, 1), done: make(chan struct{})}
		e.items[f] = map[int]*epollItem{3: it}
		e.watch(it)
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], 1)
		if _, err := efd.Write(nil, f, b[:]); err != nil {
			t.Fatal(err)
		}
		select {
		case <-woken:
		case <-time.After(time.Second):
			t.Fatal("the epoll was not woken by readiness right after the add")
		}
		close(it.done)
	}
}
