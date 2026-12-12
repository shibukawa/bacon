//go:build windows

package kernel

import (
	"encoding/binary"
	"testing"

	. "github.com/shibukawa/tct/internal/linux"
	"github.com/shibukawa/tct/internal/vfs"
)

func TestSetID(t *testing.T) {
	const x = noID
	type ids = [4]uint32 // real, effective, saved, file system
	root, user, mixed := ids{}, ids{1000, 1000, 1000, 1000}, ids{1, 2, 3, 2}
	tests := []struct {
		name       string
		uid, gid   uint64
		from       ids
		priv       bool
		a0, a1, a2 uint32
		want       ids
		err        error
	}{
		{"set root", SYS_SETUID, SYS_SETGID, root, true, 5, 0, 0, ids{5, 5, 5, 5}, nil},
		{"set to saved", SYS_SETUID, SYS_SETGID, mixed, false, 3, 0, 0, ids{1, 3, 3, 3}, nil},
		{"set to effective", SYS_SETUID, SYS_SETGID, mixed, false, 2, 0, 0, mixed, EPERM},
		{"set to root", SYS_SETUID, SYS_SETGID, user, false, 0, 0, 0, user, EPERM},
		{"set -1", SYS_SETUID, SYS_SETGID, root, true, x, 0, 0, root, EINVAL},

		{"re to root", SYS_SETREUID, SYS_SETREGID, user, false, 0, 0, 0, user, EPERM},
		{"re effective to root", SYS_SETREUID, SYS_SETREGID, user, false, x, 0, 0, user, EPERM},
		{"re swap", SYS_SETREUID, SYS_SETREGID, ids{1, 2, 2, 2}, false, 2, 1, 0, ids{2, 1, 1, 1}, nil},
		{"re effective from saved", SYS_SETREUID, SYS_SETREGID, mixed, false, x, 3, 0, ids{1, 3, 3, 3}, nil},
		{"re real from saved", SYS_SETREUID, SYS_SETREGID, mixed, false, 3, x, 0, mixed, EPERM},
		{"re effective = real keeps saved", SYS_SETREUID, SYS_SETREGID, mixed, false, x, 1, 0, ids{1, 1, 3, 1}, nil},
		{"re drop", SYS_SETREUID, SYS_SETREGID, root, true, 7, 7, 0, ids{7, 7, 7, 7}, nil},

		{"res to root", SYS_SETRESUID, SYS_SETRESGID, user, false, 0, 0, 0, user, EPERM},
		{"res checks all first", SYS_SETRESUID, SYS_SETRESGID, mixed, false, 3, 1, 0, mixed, EPERM},
		{"res permute", SYS_SETRESUID, SYS_SETRESGID, mixed, false, 3, 1, 2, ids{3, 1, 2, 1}, nil},
		{"res seteuid", SYS_SETRESUID, SYS_SETRESGID, root, true, x, 9, x, ids{0, 9, 0, 9}, nil},
		{"res seteuid back", SYS_SETRESUID, SYS_SETRESGID, ids{0, 9, 0, 9}, false, x, 0, x, root, nil},
		{"res nothing", SYS_SETRESUID, SYS_SETRESGID, ids{1, 2, 3, 1}, false, x, x, x, mixed, nil},

		{"fs root", SYS_SETFSUID, SYS_SETFSGID, root, true, 5, 0, 0, ids{0, 0, 0, 5}, nil},
		{"fs saved", SYS_SETFSUID, SYS_SETFSGID, mixed, false, 3, 0, 0, ids{1, 2, 3, 3}, nil},
		{"fs refused", SYS_SETFSUID, SYS_SETFSGID, mixed, false, 0, 0, 0, mixed, nil},
		{"fs query", SYS_SETFSUID, SYS_SETFSGID, mixed, true, x, 0, 0, mixed, nil},
	}
	for _, tt := range tests {
		for _, group := range []bool{false, true} {
			nr, f := tt.uid, tt.from
			var c Creds
			if group {
				nr = tt.gid
				c = Creds{GID: f[0], EGID: f[1], SGID: f[2], FSGID: f[3]}
			} else {
				c = Creds{UID: f[0], EUID: f[1], SUID: f[2], FSUID: f[3]}
			}
			if tt.priv {
				c.permitted, c.effective = DefaultCaps, DefaultCaps
			}
			ret := c.setID(nr, tt.a0, tt.a1, tt.a2)
			got := ids{c.UID, c.EUID, c.SUID, c.FSUID}
			if group {
				got = ids{c.GID, c.EGID, c.SGID, c.FSGID}
			}
			want := uint64(0)
			if tt.err != nil {
				want = errno(tt.err)
			} else if nr == SYS_SETFSUID || nr == SYS_SETFSGID {
				want = uint64(f[3])
			}
			if got != tt.want || ret != want {
				t.Errorf("%s (group %v): %v, %#x; want %v, %#x", tt.name, group, got, ret, tt.want, want)
			}
		}
	}
}

func caps(list ...int) (s CapSet) {
	for _, c := range list {
		s |= 1 << c
	}
	return
}

func rootCreds() Creds {
	return Creds{bounding: DefaultCaps, permitted: DefaultCaps, effective: DefaultCaps}
}

func userCreds() Creds {
	return Creds{UID: 1000, EUID: 1000, SUID: 1000, FSUID: 1000, GID: 1000, EGID: 1000, SGID: 1000, FSGID: 1000, bounding: DefaultCaps}
}

func TestCapsFollowUserID(t *testing.T) {
	const x = noID
	c := rootCreds()
	c.setID(SYS_SETRESUID, x, 1000, x)
	if c.effective != 0 || c.permitted != DefaultCaps {
		t.Errorf("seteuid: effective %x, permitted %x", c.effective, c.permitted)
	}
	c.setID(SYS_SETRESUID, x, 0, x)
	if c.effective != DefaultCaps {
		t.Errorf("seteuid back: effective %x", c.effective)
	}
	c.setID(SYS_SETFSUID, 1000, 0, 0)
	if c.effective != DefaultCaps&^fsCaps {
		t.Errorf("setfsuid: effective %x", c.effective)
	}
	c.setID(SYS_SETFSUID, 0, 0, 0)
	if c.effective != DefaultCaps {
		t.Errorf("setfsuid back: effective %x", c.effective)
	}
	c.setID(SYS_SETUID, 1000, 0, 0)
	if c.effective != 0 || c.permitted != 0 || c.bounding != DefaultCaps {
		t.Errorf("setuid: %+v", c)
	}

	// setpriv keeps the capabilities over the change and raises them again.
	c = rootCreds()
	c.prctl(8, 1, 0, 0, 0)
	c.setID(SYS_SETRESUID, 1000, 1000, 1000)
	if c.permitted != DefaultCaps || c.effective != 0 {
		t.Errorf("keepcaps: %+v", c)
	}
	if c.setID(SYS_SETRESGID, 5, 5, 5) != errno(EPERM) {
		t.Error("setresgid without an effective capability")
	}
	if err := c.setCaps(caps(capSetGID), caps(capSetGID), 0); err != nil {
		t.Fatal(err)
	}
	if c.setID(SYS_SETRESGID, 5, 5, 5) != 0 {
		t.Error("setresgid with CAP_SETGID")
	}
	if c.setCaps(caps(capSetUID), caps(capSetUID), 0) != EPERM {
		t.Error("a dropped capability came back")
	}
}

func TestExecCreds(t *testing.T) {
	suid := &vfs.Inode{Mode: S_IFREG | 0o4755, UID: 0, GID: 0}
	sgid := &vfs.Inode{Mode: S_IFREG | 0o2755, UID: 0, GID: 42}
	plain := &vfs.Inode{Mode: S_IFREG | 0o755}
	onHost := &vfs.Inode{Mode: S_IFREG | 0o4755, Host: "x"}
	withCaps := func(effective byte, c CapSet) *vfs.Inode {
		b := make([]byte, 20)
		b[0], b[3] = effective, 2
		binary.LittleEndian.PutUint32(b[4:], uint32(c))
		return &vfs.Inode{Mode: S_IFREG | 0o755, Xattr: map[string][]byte{xattrCapability: b}}
	}
	nnp := func(c Creds) Creds { c.noNewPrivs = true; return c }
	ambient := userCreds()
	ambient.permitted, ambient.inheritable, ambient.ambient = caps(10), caps(10), caps(10)
	seteuid := rootCreds()
	seteuid.setID(SYS_SETRESUID, noID, 1000, noID)
	for _, tt := range []struct {
		name                 string
		from                 Creds
		file                 *vfs.Inode
		euid, egid           uint32
		permitted, effective CapSet
		secure               bool
		err                  error
	}{
		{"root", rootCreds(), plain, 0, 0, DefaultCaps, DefaultCaps, false, nil},
		{"user", userCreds(), plain, 1000, 1000, 0, 0, false, nil},
		{"set-user-ID", userCreds(), suid, 0, 1000, DefaultCaps, DefaultCaps, true, nil},
		{"set-group-ID", userCreds(), sgid, 1000, 42, 0, 0, true, nil},
		{"set-user-ID, no new privileges", nnp(userCreds()), suid, 1000, 1000, 0, 0, false, nil},
		{"set-user-ID on a bind mount", userCreds(), onHost, 1000, 1000, 0, 0, false, nil},
		{"file capability", userCreds(), withCaps(1, caps(10)), 1000, 1000, caps(10), caps(10), true, nil},
		{"file capability, not effective", userCreds(), withCaps(0, caps(10)), 1000, 1000, caps(10), 0, true, nil},
		{"file capability outside the bounding set", userCreds(), withCaps(1, caps(14)), 1000, 1000, 0, 0, false, EPERM},
		{"file capability, no new privileges", nnp(userCreds()), withCaps(1, caps(10)), 1000, 1000, 0, 0, true, nil},
		{"ambient", ambient, plain, 1000, 1000, caps(10), caps(10), false, nil},
		{"ambient and set-user-ID", ambient, suid, 0, 1000, DefaultCaps, DefaultCaps, true, nil},
		{"effective user dropped", seteuid, plain, 1000, 0, DefaultCaps, 0, true, nil},
	} {
		c := tt.from
		secure, err := c.exec(tt.file)
		if c.EUID != tt.euid || c.EGID != tt.egid || c.permitted != tt.permitted || c.effective != tt.effective ||
			secure != tt.secure || err != tt.err {
			t.Errorf("%s: %+v, secure %v, %v", tt.name, c, secure, err)
		}
		if err == nil && (c.SUID != c.EUID || c.FSUID != c.EUID || c.SGID != c.EGID || c.FSGID != c.EGID) {
			t.Errorf("%s: saved IDs: %+v", tt.name, c)
		}
	}
}

func TestCapPrctl(t *testing.T) {
	c := rootCreds()
	for _, tt := range []struct {
		name   string
		op     int
		a1, a2 uint64
		want   uint64
	}{
		{"bounding has chown", 23, 0, 0, 1},
		{"bounding lacks sys_admin", 23, 21, 0, 0},
		{"no such capability", 23, 41, 0, errno(EINVAL)},
		{"drop chown", 24, 0, 0, 0},
		{"chown dropped", 23, 0, 0, 0},
		{"ambient needs inheritable", 47, 2, 10, errno(EPERM)},
		{"keep", 8, 1, 0, 0},
		{"kept", 7, 0, 0, 1},
		{"lock keep", 28, secKeepCaps << 1, 0, 0},
		{"keep is locked", 8, 1, 0, errno(EPERM)},
		{"unlock", 28, 0, 0, errno(EPERM)},
		{"no new privileges", 39, 0, 0, 0},
		{"set no new privileges", 38, 1, 0, 0},
		{"clear no new privileges", 38, 0, 0, errno(EINVAL)},
		{"no new privileges set", 39, 0, 0, 1},
	} {
		if got, ok := c.prctl(tt.op, tt.a1, tt.a2, 0, 0); !ok || got != tt.want {
			t.Errorf("%s: %#x, want %#x", tt.name, got, tt.want)
		}
	}
}

func TestContainerCaps(t *testing.T) {
	for _, tt := range []struct {
		privileged bool
		add, drop  []string
		want       CapSet
		bad        bool
	}{
		{want: DefaultCaps},
		{privileged: true, want: allCaps},
		{add: []string{"NET_ADMIN"}, drop: []string{"cap_chown"}, want: DefaultCaps&^1 | 1<<12},
		{add: []string{"KILL"}, drop: []string{"ALL"}, want: 1 << capKill},
		{add: []string{"ALL"}, drop: []string{"CAP_MKNOD"}, want: allCaps &^ (1 << capMknod)},
		{add: []string{"NOPE"}, bad: true},
		{drop: []string{"NOPE"}, bad: true},
	} {
		got, err := ContainerCaps(tt.privileged, tt.add, tt.drop)
		if got != tt.want || (err != nil) != tt.bad {
			t.Errorf("%+v: %x, %v", tt, got, err)
		}
	}
	if len(capNames) != capLast+1 {
		t.Errorf("%d capability names", len(capNames))
	}
}

func TestFilePermissions(t *testing.T) {
	root, user := rootCreds(), userCreds()
	user.Groups = []uint32{50}
	shadow := &vfs.Inode{Mode: S_IFREG | 0o640, GID: 42}
	mine := &vfs.Inode{Mode: S_IFREG | 0o644, UID: 1000, GID: 1000}
	for _, tt := range []struct {
		name string
		got  bool
		want bool
	}{
		{"root reads", root.access(shadow, 4) == nil, true},
		{"root can't execute", root.access(shadow, 1) == nil, false},
		{"user reads", user.access(shadow, 4) == nil, false},
		{"root chown", root.mayChown(mine, 5, 5), true},
		{"user gives away", user.mayChown(mine, 5, noID), false},
		{"user chgrp to own group", user.mayChown(mine, noID, 50), true},
		{"user chgrp to other group", user.mayChown(mine, noID, 51), false},
		{"user chgrp of another's file", user.mayChown(shadow, noID, 1000), false},
		{"user chown of nothing", user.mayChown(shadow, noID, noID), true},
		{"user kills root", user.mayKill(&root), false},
		{"user kills own", user.mayKill(&user), true},
		{"root kills user", root.mayKill(&user), true},
	} {
		if tt.got != tt.want {
			t.Errorf("%s: %v", tt.name, tt.got)
		}
	}
}

func TestDirectoryPermissions(t *testing.T) {
	fs := vfs.NewFS("")
	node := func(mode, uid uint32) *vfs.Inode {
		n := vfs.NewInode(fs, mode)
		n.UID, n.GID = uid, uid
		return n
	}
	etc, home, tmp := node(S_IFDIR|0o755, 0), node(S_IFDIR|0o755, 1000), node(S_IFDIR|0o1777, 0)
	mine, theirs := node(S_IFREG|0o644, 1000), node(S_IFREG|0o644, 0)
	myDir, theirDir := node(S_IFDIR|0o755, 1000), node(S_IFDIR|0o755, 0)
	shared := node(S_IFREG|0o666, 0)
	user := &Thread{P: &Process{Creds: userCreds()}}
	root := &Thread{P: &Process{Creds: rootCreds()}}
	for _, tt := range []struct {
		name      string
		err, want error
	}{
		{"create in /etc", user.mayCreate(etc), EACCES},
		{"create in /tmp", user.mayCreate(tmp), nil},
		{"root creates in home", root.mayCreate(home), nil},
		{"delete from /etc", user.mayDelete(etc, mine), EACCES},
		{"delete own from /tmp", user.mayDelete(tmp, mine), nil},
		{"delete another's from /tmp", user.mayDelete(tmp, theirs), EPERM},
		{"delete another's from home", user.mayDelete(home, theirs), nil},
		{"root deletes from /tmp", root.mayDelete(tmp, mine), nil},
		{"rename out of /etc", user.mayRename(etc, theirs, home, nil, false), EACCES},
		{"rename into /etc", user.mayRename(home, mine, etc, nil, false), EACCES},
		{"replace another's in /tmp", user.mayRename(home, mine, tmp, theirs, false), EPERM},
		{"rename in home", user.mayRename(home, theirDir, home, nil, false), nil},
		{"move own directory", user.mayRename(home, myDir, tmp, nil, false), nil},
		{"move another's directory", user.mayRename(home, theirDir, tmp, nil, false), EACCES},
		{"exchange with another's directory", user.mayRename(tmp, myDir, home, theirDir, true), EACCES},
		{"touch own", user.mayTouch(mine, false), nil},
		{"touch another's", user.mayTouch(theirs, true), EACCES},
		{"touch a writable file now", user.mayTouch(shared, true), nil},
		{"set the time of a writable file", user.mayTouch(shared, false), EPERM},
		{"user attribute", user.mayXattr(mine, "user.x", true), nil},
		{"user attribute of another's", user.mayXattr(theirs, "user.x", true), EACCES},
		{"read user attribute", user.mayXattr(theirs, "user.x", false), nil},
		{"capability attribute", user.mayXattr(mine, xattrCapability, true), EPERM},
		{"root capability attribute", root.mayXattr(mine, xattrCapability, true), nil},
		{"trusted attribute", root.mayXattr(mine, "trusted.x", false), ENODATA},
		{"acl of another's", user.mayXattr(theirs, "system.posix_acl_access", true), EPERM},
	} {
		if tt.err != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, tt.err, tt.want)
		}
	}
	fs.ReadOnly = true
	if err := root.mayCreate(home); err != EROFS {
		t.Errorf("read-only: %v", err)
	}

	u, r, suid := userCreds(), rootCreds(), userCreds()
	suid.EUID, suid.SUID, suid.FSUID = 0, 0, 0
	if !u.mayInspect(&u) || u.mayInspect(&r) || u.mayInspect(&suid) || r.mayInspect(&u) {
		t.Error("mayInspect")
	}
	r.effective |= caps(capSysPtrace)
	if !r.mayInspect(&u) {
		t.Error("mayInspect with CAP_SYS_PTRACE")
	}
}
