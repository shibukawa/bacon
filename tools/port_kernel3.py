"""Expose timeout-based poll/select and legacy getdents for x86_64 syscalls."""

def patch(p, pairs):
    s = open(p, encoding='utf-8').read()
    for old, new in pairs:
        assert old in s, (p, old[:80])
        s = s.replace(old, new, 1)
    open(p, 'w', encoding='utf-8').write(s)

patch('internal/kernel/poll.go', [
    ('''func (t *Thread) sysPpoll(fdsAddr, nfds, tsp, sigmask uint64) uint64 {
	if nfds > 1<<20 {
		return errno(EINVAL)
	}
	timeout, err := t.readTimeout(tsp)
	if err != nil {
		return errno(err)
	}
''', '''func (t *Thread) sysPpoll(fdsAddr, nfds, tsp, sigmask uint64) uint64 {
	timeout, err := t.readTimeout(tsp)
	if err != nil {
		return errno(err)
	}
	return t.ppoll(fdsAddr, nfds, timeout, sigmask)
}

// ppoll waits on a pollfd array; timeout < 0 means forever.
func (t *Thread) ppoll(fdsAddr, nfds uint64, timeout time.Duration, sigmask uint64) uint64 {
	if nfds > 1<<20 {
		return errno(EINVAL)
	}
	var err error
'''),
    ('''func (t *Thread) sysPselect(nfds int, rfds, wfds, efds, tsp, sigdata uint64) uint64 {
	if nfds < 0 || nfds > 1<<16 {
		return errno(EINVAL)
	}
	timeout, err := t.readTimeout(tsp)
	if err != nil {
		return errno(err)
	}
''', '''func (t *Thread) sysPselect(nfds int, rfds, wfds, efds, tsp, sigdata uint64) uint64 {
	timeout, err := t.readTimeout(tsp)
	if err != nil {
		return errno(err)
	}
	return t.pselect(nfds, rfds, wfds, efds, timeout, sigdata)
}

// pselect implements select over fd_sets; timeout < 0 means forever.
func (t *Thread) pselect(nfds int, rfds, wfds, efds uint64, timeout time.Duration, sigdata uint64) uint64 {
	if nfds < 0 || nfds > 1<<16 {
		return errno(EINVAL)
	}
'''),
])

patch('internal/kernel/fs.go', [
    ('''func (t *Thread) sysGetdents64(fd int, buf uint64, count uint64) uint64 {''',
     '''func (t *Thread) sysGetdents64(fd int, buf uint64, count uint64) uint64 {
	return t.getdents(fd, buf, count, false)
}

// getdents fills linux_dirent64 records, or the legacy linux_dirent layout
// (d_type stored in the last byte of the record) when legacy is set.
func (t *Thread) getdents(fd int, buf uint64, count uint64, legacy bool) uint64 {'''),
    ('''		reclen := (19 + len(name) + 1 + 7) &^ 7''', '''		reclen := (19 + len(name) + 1 + 7) &^ 7
		if legacy {
			reclen = (18 + len(name) + 2 + 7) &^ 7
		}'''),
    ('''		binary.LittleEndian.PutUint16(rec[16:], uint16(reclen))
		rec[18] = typ
		copy(rec[19:], name)''', '''		binary.LittleEndian.PutUint16(rec[16:], uint16(reclen))
		if legacy {
			copy(rec[18:], name)
			rec[reclen-1] = typ
		} else {
			rec[18] = typ
			copy(rec[19:], name)
		}'''),
])
print('ok')
