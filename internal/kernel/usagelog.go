package kernel

import (
	"sort"
	"sync"
	"time"
)

const (
	usageEvery = 10 * time.Millisecond // between totals
	usageKept  = 60 * time.Second
	// usageShort is how short a time may be for UsedIn.
	usageShort = usageEvery
)

// Used is what the whole container used in some time. Times are in ns.
type Used struct {
	CPU           int64 // without File
	File          int64 // in file I/O with the host, which is mostly waiting
	Read, Written int64 // bytes, see ioCount
}

// usageLog has totals of the container from the time it is watched, see
// Kernel.Watch.
type usageLog struct {
	mu      sync.Mutex
	on      bool
	entries []usageEntry // oldest first
}

type usageEntry struct {
	at    int64 // Unix ns
	total Used
}

func (k *Kernel) totals() usageEntry {
	u := k.Usage()
	return usageEntry{preciseNow(), Used{
		CPU: max(0, u.UserNs+u.SysNs-u.FileNs), File: u.FileNs, Read: int64(u.ReadBytes), Written: int64(u.WriteBytes),
	}}
}

// logUsage runs while the container is watched.
func (k *Kernel) logUsage() {
	l := &k.usageLog
	for {
		start := time.Now()
		l.add(k.totals())
		// With very many threads this takes longer. Then it happens less often.
		time.Sleep(max(usageEvery, 50*time.Since(start)))
		l.mu.Lock()
		if !k.watched() || !k.Running() {
			l.on = false
			l.mu.Unlock()
			return
		}
		l.mu.Unlock()
	}
}

func (l *usageLog) add(e usageEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n := len(l.entries); n > 0 && e.at <= l.entries[n-1].at {
		return // taken at the same time as another, or the clock was set back
	}
	l.entries = append(l.entries, e)
	if n := len(l.entries); n%1000 == 0 {
		old := e.at - int64(usageKept)
		i := sort.Search(n, func(i int) bool { return l.entries[i].at >= old })
		l.entries = append([]usageEntry(nil), l.entries[i:]...)
	}
}

// UsedIn returns what the container used between two times (Unix ns), or
// false if that is not known or the time is too short to tell.
func (k *Kernel) UsedIn(start, end int64) (Used, bool) {
	if end-start < int64(usageShort) {
		return Used{}, false
	}
	l := &k.usageLog
	l.mu.Lock()
	n := len(l.entries)
	late := l.on && n > 0 && l.entries[n-1].at < end
	l.mu.Unlock()
	if late { // a span may come right after its end
		l.add(k.totals())
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok1 := l.totalAt(start)
	b, ok2 := l.totalAt(end)
	if !ok1 || !ok2 {
		return Used{}, false
	}
	return Used{
		CPU: max(0, b.CPU-a.CPU), File: max(0, b.File-a.File), Read: max(0, b.Read-a.Read), Written: max(0, b.Written-a.Written),
	}, true
}

// totalAt returns the totals at a time between two entries. It is false if
// these are far apart: nobody watched then.
func (l *usageLog) totalAt(t int64) (Used, bool) {
	i := sort.Search(len(l.entries), func(i int) bool { return l.entries[i].at >= t })
	if i == len(l.entries) {
		return Used{}, false
	}
	b := l.entries[i]
	if b.at == t {
		return b.total, true
	}
	if i == 0 || b.at-l.entries[i-1].at > int64(20*usageEvery) {
		return Used{}, false
	}
	a := l.entries[i-1]
	f := float64(t-a.at) / float64(b.at-a.at)
	mix := func(a, b int64) int64 { return a + int64(f*float64(b-a)) }
	return Used{
		mix(a.total.CPU, b.total.CPU), mix(a.total.File, b.total.File), mix(a.total.Read, b.total.Read), mix(a.total.Written, b.total.Written),
	}, true
}
