package kernel

import (
	"encoding/binary"

	. "github.com/shibukawa/bacon/internal/linux"
)

// maxGroups is NGROUPS_MAX.
const maxGroups = 65536

// noID is the -1 that leaves an ID unchanged.
const noID = 0xFFFFFFFF

// idSet is one family of IDs, user or group. The rules are the same for both.
type idSet struct{ r, e, s, fs uint32 }

func (o idSet) has(id uint32) bool { return id == o.r || id == o.e || id == o.s }

// set is setuid and setgid.
func (o idSet) set(id uint32, priv bool) (idSet, error) {
	switch {
	case id == noID:
		return o, EINVAL
	case priv:
		return idSet{id, id, id, id}, nil
	case id == o.r || id == o.s:
		o.e, o.fs = id, id
		return o, nil
	}
	return o, EPERM
}

// setRE is setreuid and setregid.
func (o idSet) setRE(r, e uint32, priv bool) (idSet, error) {
	if !priv && (r != noID && r != o.r && r != o.e || e != noID && !o.has(e)) {
		return o, EPERM
	}
	n := o
	if r != noID {
		n.r = r
	}
	if e != noID {
		n.e = e
	}
	if r != noID || e != noID && e != o.r {
		n.s = n.e
	}
	n.fs = n.e
	return n, nil
}

// setRES is setresuid and setresgid.
func (o idSet) setRES(r, e, s uint32, priv bool) (idSet, error) {
	n := o
	for _, x := range []struct {
		id  uint32
		dst *uint32
	}{{r, &n.r}, {e, &n.e}, {s, &n.s}} {
		if x.id == noID {
			continue
		}
		if !priv && !o.has(x.id) {
			return o, EPERM
		}
		*x.dst = x.id
	}
	n.fs = n.e
	return n, nil
}

// setFS is setfsuid and setfsgid, which report nothing when they refuse.
func (o idSet) setFS(id uint32, priv bool) idSet {
	if id != noID && (priv || o.has(id) || id == o.fs) {
		o.fs = id
	}
	return o
}

// setID changes c as the system call nr asks.
func (c *Creds) setID(nr uint64, a0, a1, a2 uint32) uint64 {
	u := idSet{c.UID, c.EUID, c.SUID, c.FSUID}
	g := idSet{c.GID, c.EGID, c.SGID, c.FSGID}
	old := u
	ucap, gcap := c.effective.has(capSetUID), c.effective.has(capSetGID)
	var err error
	var ret uint64
	switch nr {
	case SYS_SETUID:
		u, err = u.set(a0, ucap)
	case SYS_SETGID:
		g, err = g.set(a0, gcap)
	case SYS_SETREUID:
		u, err = u.setRE(a0, a1, ucap)
	case SYS_SETREGID:
		g, err = g.setRE(a0, a1, gcap)
	case SYS_SETRESUID:
		u, err = u.setRES(a0, a1, a2, ucap)
	case SYS_SETRESGID:
		g, err = g.setRES(a0, a1, a2, gcap)
	case SYS_SETFSUID:
		ret = uint64(u.fs)
		u = u.setFS(a0, ucap)
	case SYS_SETFSGID:
		ret = uint64(g.fs)
		g = g.setFS(a0, gcap)
	}
	if err != nil {
		return errno(err)
	}
	c.UID, c.EUID, c.SUID, c.FSUID = u.r, u.e, u.s, u.fs
	c.GID, c.EGID, c.SGID, c.FSGID = g.r, g.e, g.s, g.fs
	if u != old {
		c.fixup(old, nr == SYS_SETFSUID)
	}
	return ret
}

// creds returns a copy that other threads don't change.
func (p *Process) creds() Creds {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.Creds
}

// sysSetid holds p.mu: libc makes every thread of the process repeat the
// call, and the IDs belong to the process here.
func (t *Thread) sysSetid(nr, a0, a1, a2 uint64) uint64 {
	p := t.P
	p.mu.Lock()
	defer p.mu.Unlock()
	old := p.Creds
	ret := p.Creds.setID(nr, uint32(a0), uint32(a1), uint32(a2))
	c := &p.Creds
	if c.EUID != old.EUID || c.EGID != old.EGID || c.FSUID != old.FSUID || c.FSGID != old.FSGID {
		// As commit_creds does. Linux clears it for the thread that
		// changed its credentials, and libc has every thread repeat the
		// call; here only the first call changes them, for all.
		for _, th := range p.threads {
			th.pdeathSig.Store(0)
		}
	}
	return ret
}

func (t *Thread) sysSetgroups(size, list uint64) uint64 {
	p := t.P
	if !p.Creds.effective.has(capSetGID) {
		return errno(EPERM)
	}
	n := uint32(size)
	if n > maxGroups {
		return errno(EINVAL)
	}
	b := make([]byte, 4*n)
	if n > 0 {
		if err := p.MM.CopyIn(list, b); err != nil {
			return errno(EFAULT)
		}
	}
	g := make([]uint32, n)
	for i := range g {
		g[i] = binary.LittleEndian.Uint32(b[4*i:])
		if g[i] == noID {
			return errno(EINVAL)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Creds.Groups = g
	return 0
}
