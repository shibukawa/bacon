"""Move remaining arch-specific layouts behind per-arch helpers."""

def patch(p, pairs):
    s = open(p, encoding='utf-8').read()
    for old, new in pairs:
        assert old in s, (p, old[:80])
        s = s.replace(old, new, 1)
    open(p, 'w', encoding='utf-8').write(s)

patch('internal/kernel/poll.go', [
    ('''		var b [16]byte
		if err := t.P.MM.CopyIn(evAddr, b[:]); err != nil {
			f.DecRef()
			return errno(EFAULT)
		}
		events = binary.LittleEndian.Uint32(b[0:])
		data = binary.LittleEndian.Uint64(b[8:])''', '''		var b [epollEventSize]byte
		if err := t.P.MM.CopyIn(evAddr, b[:]); err != nil {
			f.DecRef()
			return errno(EFAULT)
		}
		events = binary.LittleEndian.Uint32(b[0:])
		data = binary.LittleEndian.Uint64(b[epollDataOff:])'''),
    ('''	b := make([]byte, 16*len(evs))
	for i, ev := range evs {
		binary.LittleEndian.PutUint32(b[16*i:], ev.events)
		binary.LittleEndian.PutUint64(b[16*i+8:], ev.data)
	}''', '''	b := make([]byte, epollEventSize*len(evs))
	for i, ev := range evs {
		binary.LittleEndian.PutUint32(b[epollEventSize*i:], ev.events)
		binary.LittleEndian.PutUint64(b[epollEventSize*i+epollDataOff:], ev.data)
	}'''),
])

fs = 'internal/kernel/fs.go'
s = open(fs, encoding='utf-8').read()
i = s.index('func encodeStat(s Stat) []byte {')
j = s.index('func (t *Thread) statAt(')
stat_arm = s[i:j]
s = s[:i] + s[j:]
open(fs, 'w', encoding='utf-8').write(s)

pf = 'internal/kernel/procfs.go'
s = open(pf, encoding='utf-8').read()
i = s.index('func cpuinfo() string {')
j = s.index('\n}\n', i) + 3
cpu_arm = s[i:j]
s = s[:i] + s[j:]
open(pf, 'w', encoding='utf-8').write(s)

patch('internal/kernel/syscall.go', [
    ('\tput(4, "aarch64")', '\tput(4, unameMachine)'),
    ('\t\treturn t.sysClone(a0, a1, a2, a3, a4)', '\t\treturn t.archClone(a0, a1, a2, a3, a4)'),
])

a = open('internal/kernel/arch_arm64.go', encoding='utf-8').read()
a = a.replace('package kernel\n', '''package kernel

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"strings"
)

// struct epoll_event is 16 bytes (naturally aligned) on arm64.
const (
	epollEventSize = 16
	epollDataOff   = 8
)

// archClone decodes clone(flags, newsp, parent_tid, tls, child_tid).
func (t *Thread) archClone(flags, newsp, ptid, tls, ctid uint64) uint64 {
	return t.sysClone(flags, newsp, ptid, tls, ctid)
}

// archSyscall handles system calls that only exist on this architecture.
func (t *Thread) archSyscall(nr, a0, a1, a2, a3, a4, a5 uint64) (uint64, bool) {
	return 0, false
}

// encodeStat lays out struct stat (asm-generic, 128 bytes).
''', 1)
a = a.replace('// encodeStat lays out struct stat (asm-generic, 128 bytes).\n', '// encodeStat lays out struct stat (asm-generic, 128 bytes).\n' + stat_arm.replace('func encodeStat', 'func encodeStat', 1) + '\n' + cpu_arm + '\n', 1)
open('internal/kernel/arch_arm64.go', 'w', encoding='utf-8').write(a)
print('ok')
