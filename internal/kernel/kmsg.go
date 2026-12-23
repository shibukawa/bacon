package kernel

// /dev/kmsg, the kernel's log, for Android: init and ueventd write their
// messages to it, logd reads them. A write is a record ("<6>tag: text");
// a read returns one record as Linux formats it ("6,SEQ,USEC,-;tag: text"),
// waiting for one if there is none. Old records go when the buffer is full.
// BACON_TRACE_KMSG copies the records to bacon's standard error.

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

const (
	kmsgMinor = 11
	kmsgKeep  = 1 << 18 // bytes of records kept
)

var kmsgTrace = os.Getenv("BACON_TRACE_KMSG") != ""

type kmsgRecord struct {
	seq  uint64
	pri  int
	at   time.Duration // since boot
	text string
}

type kmsgLog struct {
	mu    sync.Mutex
	recs  []kmsgRecord
	size  int
	next  uint64 // seq of the next record
	q     WaitQueue
	start time.Time
}

func (k *Kernel) setupKmsg(dev *vfs.Inode) {
	k.kmsg = &kmsgLog{start: time.Now()}
	n := vfs.NewInode(dev.FS, S_IFCHR|0o600)
	n.Rdev = vfs.Mkdev(1, kmsgMinor)
	dev.SetChild("kmsg", n)
}

// add stores the records of one write: a line each, with the priority of
// "<N>" in front (6, info, without).
func (l *kmsgLog) add(p []byte) {
	l.mu.Lock()
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		pri := 6
		if rest, ok := strings.CutPrefix(line, "<"); ok {
			if n, text, ok := strings.Cut(rest, ">"); ok {
				if v, err := strconv.Atoi(n); err == nil {
					pri, line = v, text
				}
			}
		}
		r := kmsgRecord{seq: l.next, pri: pri, at: time.Since(l.start), text: line}
		l.next++
		l.recs = append(l.recs, r)
		l.size += len(line) + 32
		for l.size > kmsgKeep && len(l.recs) > 1 {
			l.size -= len(l.recs[0].text) + 32
			l.recs = l.recs[1:]
		}
		if kmsgTrace {
			fmt.Fprintf(os.Stderr, "kmsg: <%d>%s\n", pri, line)
		}
	}
	l.mu.Unlock()
	l.q.Notify()
}

// kmsgFile is an open of /dev/kmsg; it reads from its own position.
type kmsgFile struct {
	fileBase
	l   *kmsgLog
	mu  sync.Mutex
	seq uint64
}

func (k *Kernel) openKmsg() FileOps {
	l := k.kmsg
	l.mu.Lock()
	defer l.mu.Unlock()
	f := &kmsgFile{l: l, seq: l.next}
	if len(l.recs) > 0 {
		f.seq = l.recs[0].seq // from the oldest kept, as in Linux
	}
	return f
}

func (f *kmsgFile) Write(t *Thread, _ *File, p []byte) (int, error) {
	f.l.add(p)
	return len(p), nil
}

func (f *kmsgFile) Read(t *Thread, file *File, p []byte) (int, error) {
	l := f.l
	var ch chan struct{}
	defer func() {
		if ch != nil {
			l.q.Unsubscribe(ch)
		}
	}()
	for {
		f.mu.Lock()
		l.mu.Lock()
		var r *kmsgRecord
		if len(l.recs) > 0 {
			if first := l.recs[0].seq; f.seq < first {
				f.seq = first // overwritten meanwhile (Linux says EPIPE once)
			}
			if i := f.seq - l.recs[0].seq; i < uint64(len(l.recs)) {
				r = &l.recs[i]
			}
		}
		if r != nil {
			line := fmt.Sprintf("%d,%d,%d,-;%s\n", r.pri, r.seq, r.at.Microseconds(), r.text)
			l.mu.Unlock()
			if len(p) < len(line) {
				f.mu.Unlock()
				return 0, EINVAL
			}
			f.seq++
			f.mu.Unlock()
			return copy(p, line), nil
		}
		l.mu.Unlock()
		f.mu.Unlock()
		if file.NonBlock() {
			return 0, EAGAIN
		}
		if ch == nil {
			ch = make(chan struct{}, 1)
			l.q.Subscribe(ch)
			continue
		}
		if err := t.Block(ch, -1); err == EINTR {
			return 0, ERESTARTSYS
		}
	}
}

// Seek goes to the oldest record (SEEK_SET) or past the newest (SEEK_END).
func (f *kmsgFile) Seek(_ *File, off int64, whence int) (int64, error) {
	if off != 0 {
		return 0, EINVAL
	}
	l := f.l
	f.mu.Lock()
	defer f.mu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	switch whence {
	case 0:
		f.seq = l.next
		if len(l.recs) > 0 {
			f.seq = l.recs[0].seq
		}
	case 2:
		f.seq = l.next
	default:
		return 0, EINVAL
	}
	return 0, nil
}

func (f *kmsgFile) Readiness(mask uint32) uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.l.mu.Lock()
	defer f.l.mu.Unlock()
	r := mask & POLLOUT
	if f.seq < f.l.next {
		r |= mask & (POLLIN | POLLRDNORM)
	}
	return r
}

func (f *kmsgFile) Queue() *WaitQueue { return &f.l.q }

func (f *kmsgFile) Stat(*File) (Stat, error) {
	return Stat{Mode: S_IFCHR | 0o600, Rdev: vfs.Mkdev(1, kmsgMinor), Nlink: 1, Blksize: 4096}, nil
}
