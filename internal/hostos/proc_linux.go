package hostos

import (
	"bytes"
	"os"
	"strconv"
	"sync"
)

// ProcessStartTime returns when process pid started, in microseconds since
// the epoch, or 0 if there is no such process. Together with the ID it names
// a process for good: IDs are reused, start times with them are not.
func ProcessStartTime(pid uint32) uint64 {
	b, err := os.ReadFile("/proc/" + strconv.FormatUint(uint64(pid), 10) + "/stat")
	if err != nil {
		return 0
	}
	// The name in parentheses may contain anything; the fields follow its end.
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return 0
	}
	f := bytes.Fields(b[i+1:])
	if len(f) < 20 {
		return 0
	}
	ticks, err := strconv.ParseUint(string(f[19]), 10, 64) // field 22, starttime
	if err != nil {
		return 0
	}
	// Clock ticks since boot; USER_HZ is 100 on every architecture Go supports.
	return bootTime()*1_000_000 + ticks*10_000
}

// bootTime returns the btime of /proc/stat (seconds since the epoch), which
// stays the same until the next boot.
var bootTime = sync.OnceValue(func() uint64 {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0
	}
	for line := range bytes.Lines(b) {
		if v, ok := bytes.CutPrefix(line, []byte("btime ")); ok {
			n, _ := strconv.ParseUint(string(bytes.TrimSpace(v)), 10, 64)
			return n
		}
	}
	return 0
})
