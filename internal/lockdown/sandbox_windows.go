package lockdown

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The files that a container's process reaches on Windows.
//
// The server starts it with a restricted token: its own, with a list of
// restricting SIDs. Windows then checks each access twice, once for the user
// and once for that list alone, and both must allow it. The user's files
// grant the user, SYSTEM and Administrators, none of which is in the list, so
// the process cannot open them. In the list are
//
//   - Everyone, Users and RESTRICTED: what the DLLs, sockets, sound and the
//     GPU need. So files that every user of the machine may read stay
//     readable (Windows, Program Files, a folder made in C:\), but not
//     writable, as Users may not write them;
//   - SIDs of bacon's own (ownSID), which only the directories of the image
//     store name in their access lists: one for what all containers read (the
//     layers), and one for each directory that this process may write.
//
// They are no secrets: an access list entry for them gives nothing to a token
// that does not also pass the check for the user.
//
// Bind mounts may be anywhere, and changing the access lists of the user's
// files is out of the question. The server opens what is in them for the
// process (package vfs, hostbroker_windows.go).

// Kinds of ownSID, its first number.
const (
	sidStore = 1 + iota // reads the images of a store
	sidDir              // writes one directory
	sidStub             // the stubs that run guest code without WHP
)

// ownSID returns S-1-9-kind-a-b-c-d for what, a path. (9 is the resource
// manager authority; nothing in Windows grants it anything.)
func ownSID(kind uint32, what string) (*windows.SID, error) {
	b := sha256.Sum256([]byte("bacon " + strings.ToLower(filepath.Clean(what))))
	le := binary.LittleEndian
	auth := windows.SidIdentifierAuthority{Value: [6]byte{0, 0, 0, 0, 0, 9}}
	var sid *windows.SID
	err := windows.AllocateAndInitializeSid(&auth, 5, kind, le.Uint32(b[0:]), le.Uint32(b[4:]), le.Uint32(b[8:]), le.Uint32(b[12:]), 0, 0, 0, &sid)
	if err != nil {
		return nil, fmt.Errorf("lockdown: a SID: %w", err)
	}
	return sid, nil
}

const (
	accessRead  = windows.FILE_GENERIC_READ | windows.FILE_GENERIC_EXECUTE
	accessWrite = accessRead | windows.FILE_GENERIC_WRITE | windows.DELETE
)

// entry refers to sid without keeping it from the garbage collector.
func entry(sid *windows.SID, mask windows.ACCESS_MASK, inherit uint32) windows.EXPLICIT_ACCESS {
	return windows.EXPLICIT_ACCESS{AccessPermissions: mask, AccessMode: windows.GRANT_ACCESS, Inheritance: inherit,
		Trustee: windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeType: windows.TRUSTEE_IS_UNKNOWN, TrusteeValue: windows.TrusteeValueFromSID(sid)}}
}

const inheritAll = windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT

// isOwn reports whether sid is an ownSID.
func isOwn(sid *windows.SID) bool {
	return sid.IdentifierAuthority().Value == [6]byte{0, 0, 0, 0, 0, 9} && sid.SubAuthorityCount() == 5
}

// aces calls f for each entry of acl that allows something.
func aces(acl *windows.ACL, f func(i uint32, a *windows.ACCESS_ALLOWED_ACE, sid *windows.SID)) {
	if acl == nil {
		return
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var a *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, i, &a) == nil && a.Header.AceType == windows.ACCESS_ALLOWED_ACE_TYPE {
			f(i, a, (*windows.SID)(unsafe.Pointer(&a.SidStart)))
		}
	}
}

// grant lets sid do mask with path (and, with inherit, what is in it),
// besides what its access list allows already. With only, the entries of other
// SIDs of bacon's go.
func grant(path string, sid *windows.SID, mask windows.ACCESS_MASK, inherit uint32, only bool) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("lockdown: access list of %s: %w", path, err)
	}
	old, _, err := sd.DACL()
	if err != nil || old == nil {
		return nil // everybody may do everything (a file system without access lists)
	}
	have := false
	var revoke []windows.EXPLICIT_ACCESS
	var keep []*windows.SID
	aces(old, func(_ uint32, a *windows.ACCESS_ALLOWED_ACE, s *windows.SID) {
		switch {
		case s.Equals(sid):
			have = have || a.Mask&mask == mask && uint32(a.Header.AceFlags)&inheritAll == inherit
		case only && isOwn(s):
			c, err := s.Copy()
			if err != nil {
				return
			}
			e := entry(c, 0, 0)
			e.AccessMode = windows.REVOKE_ACCESS
			revoke, keep = append(revoke, e), append(keep, c)
		}
	})
	if have && len(revoke) == 0 {
		return nil
	}
	acl, err := windows.ACLFromEntries(append(revoke, entry(sid, mask, inherit)), old)
	runtime.KeepAlive(sid)
	runtime.KeepAlive(keep)
	if err == nil {
		// This also takes the entries that path has from its parent anew,
		// and gives what is in path its own.
		err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
	}
	if err != nil {
		return fmt.Errorf("lockdown: access list of %s: %w", path, err)
	}
	return nil
}

// grantProgram lets confined processes start from the file path, or load it.
// Those of Program Files may be read by everybody; others are the user's.
func grantProgram(path string) error {
	rc, err := windows.CreateWellKnownSid(windows.WinRestrictedCodeSid)
	if err != nil {
		return err
	}
	users, err := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
	if err != nil {
		return err
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("lockdown: access list of %s: %w", path, err)
	}
	readable := false
	if acl, _, err := sd.DACL(); err == nil {
		aces(acl, func(_ uint32, a *windows.ACCESS_ALLOWED_ACE, s *windows.SID) {
			readable = readable || s.Equals(users) && a.Mask&accessRead == accessRead
		})
	}
	if readable {
		return nil
	}
	return grant(path, rc, accessRead, windows.NO_INHERITANCE, false)
}

var stores sync.Map // the roots that grantStore has done

// grantStore lets the processes of all containers read the images.
func grantStore(root string) error {
	if _, done := stores.Load(root); done {
		return nil
	}
	sid, err := ownSID(sidStore, root)
	if err != nil {
		return err
	}
	if err := grant(root, sid, accessRead, windows.NO_INHERITANCE, false); err != nil {
		return err
	}
	// Layers are written in tmp and moved from there with the access list
	// that they got in it.
	for _, d := range []string{"layers", "images", "blobs", "tmp"} {
		p := filepath.Join(root, d)
		if err := os.MkdirAll(p, 0o755); err != nil {
			return err
		}
		if err := grant(p, sid, accessRead, inheritAll, false); err != nil {
			return err
		}
	}
	stores.Store(root, true)
	return nil
}

// GrantDir lets the process that is started with dir in Process.Write write
// in it, and no other process of a container any more. It creates dir.
func GrantDir(dir string) error { return grantDirTo(dir, dir) }

// GrantCopy lets the process of the directory from write dir, where it puts a
// copy of its container, until GrantDir of the copy's process.
func GrantCopy(from, dir string) error {
	if Disabled() {
		return nil
	}
	return grantDirTo(dir, from)
}

func grantDirTo(dir, to string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	sid, err := ownSID(sidDir, to)
	if err != nil {
		return err
	}
	return grant(dir, sid, accessWrite, inheritAll, true)
}

// Inherit gives a file that was moved the access list of its directory.
func Inherit(path string) error {
	if Disabled() {
		return nil
	}
	empty, err := windows.SecurityDescriptorFromString("D:")
	if err != nil {
		return err
	}
	acl, _, err := empty.DACL()
	if err != nil {
		return err
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		return fmt.Errorf("lockdown: access list of %s: %w", path, err)
	}
	return nil
}

// Process is a process of a container that Prepare confines from its start.
type Process struct {
	Root     string   // the image store
	Write    []string // its own directories, created if needed
	Programs []string // DLLs that it loads, besides those of Windows
}

// Prepare makes cmd start confined. done must be called after cmd has started
// (or failed to).
func Prepare(cmd *exec.Cmd, p Process) (done func(), err error) {
	done = func() {}
	if Disabled() {
		return done, nil
	}
	t, err := p.token(windows.TokenPrimary)
	if err != nil {
		return done, err
	}
	for _, f := range append([]string{cmd.Path}, p.Programs...) {
		if err := grantProgram(f); err != nil {
			t.Close()
			return done, err
		}
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Token = syscall.Token(t)
	if cmd.Env == nil {
		cmd.Env = os.Environ() // else Go takes the variables of a new session
	}
	sd, err := p.security()
	if err != nil {
		t.Close()
		return done, err
	}
	sa := &syscall.SecurityAttributes{SecurityDescriptor: uintptr(unsafe.Pointer(sd))}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	cmd.SysProcAttr.ProcessAttributes = sa
	return func() {
		runtime.KeepAlive(sd) // sa does not
		t.Close()
	}, nil
}

// security returns the access list of the process. The containers' processes
// may see of each other whether they still run (package pcache), no more.
func (p Process) security() (*windows.SECURITY_DESCRIPTOR, error) {
	sid, err := ownSID(sidStore, p.Root)
	if err != nil {
		return nil, err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	return windows.SecurityDescriptorFromString(fmt.Sprintf("D:(A;;GA;;;SY)(A;;GA;;;%s)(A;;%#x;;;%s)", user.User.Sid,
		windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, sid))
}

func (p Process) token(kind uint32) (windows.Token, error) {
	if err := grantStore(p.Root); err != nil {
		return 0, err
	}
	var sids []windows.SIDAndAttributes
	for _, w := range []windows.WELL_KNOWN_SID_TYPE{windows.WinWorldSid, windows.WinBuiltinUsersSid, windows.WinRestrictedCodeSid} {
		s, err := windows.CreateWellKnownSid(w)
		if err != nil {
			return 0, err
		}
		sids = append(sids, windows.SIDAndAttributes{Sid: s})
	}
	add := func(kind uint32, what string) error {
		s, err := ownSID(kind, what)
		if err == nil {
			sids = append(sids, windows.SIDAndAttributes{Sid: s})
		}
		return err
	}
	if err := add(sidStore, p.Root); err != nil {
		return 0, err
	}
	for i, d := range p.Write {
		if kind == windows.TokenPrimary {
			if err := GrantDir(d); err != nil {
				return 0, err
			}
		}
		if err := add(sidDir, d); err != nil {
			return 0, err
		}
		if i == 0 {
			if err := add(sidStub, d); err != nil {
				return 0, err
			}
		}
	}
	if kind == windows.TokenImpersonation {
		au, err := windows.CreateWellKnownSid(windows.WinAuthenticatedUserSid)
		if err != nil {
			return 0, err
		}
		sids = append(sids, windows.SIDAndAttributes{Sid: au})
	}
	return restricted(sids)
}

var createRestrictedToken = windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateRestrictedToken")

// restricted returns this process's token without privileges and with the
// restricting SIDs sids. What a process with it creates is for the user,
// SYSTEM and its own SIDs.
func restricted(sids []windows.SIDAndAttributes) (windows.Token, error) {
	const disableMaxPrivilege = 1
	var self, t windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ASSIGN_PRIMARY|windows.TOKEN_ADJUST_DEFAULT, &self); err != nil {
		return 0, fmt.Errorf("lockdown: OpenProcessToken: %w", err)
	}
	defer self.Close()
	if ok, _, err := createRestrictedToken.Call(uintptr(self), disableMaxPrivilege, 0, 0, 0, 0,
		uintptr(len(sids)), uintptr(unsafe.Pointer(&sids[0])), uintptr(unsafe.Pointer(&t))); ok == 0 {
		return 0, fmt.Errorf("lockdown: CreateRestrictedToken: %w", err)
	}
	if err := setDefaultDACL(t, sids); err != nil {
		t.Close()
		return 0, err
	}
	return t, nil
}

func setDefaultDACL(t windows.Token, sids []windows.SIDAndAttributes) error {
	user, err := t.GetTokenUser()
	if err != nil {
		return fmt.Errorf("lockdown: GetTokenUser: %w", err)
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return err
	}
	es := []windows.EXPLICIT_ACCESS{entry(user.User.Sid, windows.GENERIC_ALL, 0), entry(system, windows.GENERIC_ALL, 0)}
	for _, s := range sids {
		if isOwn(s.Sid) && s.Sid.SubAuthority(0) == sidDir {
			es = append(es, entry(s.Sid, windows.GENERIC_ALL, 0))
		}
	}
	acl, err := windows.ACLFromEntries(es, nil)
	runtime.KeepAlive(user)
	runtime.KeepAlive(system)
	runtime.KeepAlive(sids)
	if err != nil {
		return fmt.Errorf("lockdown: default access list: %w", err)
	}
	d := struct{ acl *windows.ACL }{acl}
	if err := windows.SetTokenInformation(t, windows.TokenDefaultDacl, (*byte)(unsafe.Pointer(&d)), uint32(unsafe.Sizeof(d))); err != nil {
		return fmt.Errorf("lockdown: default access list: %w", err)
	}
	return nil
}

// HypervisorToken gives process pid, which was started with Prepare for p, a
// token for making a VM, and returns its handle there. Windows lets
// "Authenticated Users" open the hypervisor, whom the process's own token
// leaves out because they may write many files outside of the user's folder.
// The process takes it for that moment only, before it runs guest code
// (package whp), and closes it. Each process must get it only once.
func HypervisorToken(pid int, p Process) (uint64, error) {
	t, err := p.token(windows.TokenImpersonation)
	if err != nil {
		return 0, err
	}
	defer t.Close()
	var imp windows.Token
	if err := windows.DuplicateTokenEx(t, windows.TOKEN_IMPERSONATE|windows.TOKEN_QUERY, nil, windows.SecurityImpersonation, windows.TokenImpersonation, &imp); err != nil {
		return 0, fmt.Errorf("lockdown: DuplicateTokenEx: %w", err)
	}
	defer imp.Close()
	proc, err := windows.OpenProcess(windows.PROCESS_DUP_HANDLE, false, uint32(pid))
	if err != nil {
		return 0, fmt.Errorf("lockdown: OpenProcess: %w", err)
	}
	defer windows.CloseHandle(proc)
	var theirs windows.Handle
	if err := windows.DuplicateHandle(windows.CurrentProcess(), windows.Handle(imp), proc, &theirs, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return 0, fmt.Errorf("lockdown: DuplicateHandle: %w", err)
	}
	return uint64(theirs), nil
}

// ownSIDs returns the restricting SIDs of this process that are bacon's.
func ownSIDs(kind uint32) ([]*windows.SID, error) {
	var t windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &t); err != nil {
		return nil, err
	}
	defer t.Close()
	var n uint32
	windows.GetTokenInformation(t, windows.TokenRestrictedSids, nil, 0, &n)
	if n == 0 {
		return nil, errors.New("lockdown: no restricting SIDs")
	}
	b := make([]uint64, n/8+1)
	if err := windows.GetTokenInformation(t, windows.TokenRestrictedSids, (*byte)(unsafe.Pointer(&b[0])), n, &n); err != nil {
		return nil, err
	}
	var out []*windows.SID
	for _, g := range (*windows.Tokengroups)(unsafe.Pointer(&b[0])).AllGroups() {
		if isOwn(g.Sid) && g.Sid.SubAuthority(0) == kind {
			c, err := g.Sid.Copy()
			if err != nil {
				return nil, err
			}
			out = append(out, c)
		}
	}
	return out, nil
}

// Confined reports whether Prepare limited the files of this process.
var Confined = sync.OnceValue(func() bool {
	s, err := ownSIDs(sidStore)
	return err == nil && len(s) > 0
})

// StubSID returns the SID for the stubs of this process, or nil if the
// process is not confined: the restricting SIDs of a process that a confined
// one starts can only be some of its own.
func StubSID() *windows.SID {
	if s, err := ownSIDs(sidStub); err == nil && len(s) > 0 {
		return s[0]
	}
	return nil
}

// SharedSecurity returns the access list for what the processes of all
// containers of the store at root share (package pcache): for the user,
// SYSTEM and them.
func SharedSecurity(root string) (*windows.SecurityAttributes, error) {
	sid, err := ownSID(sidStore, root)
	if err != nil {
		return nil, err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	sd, err := windows.SecurityDescriptorFromString("D:(A;;GA;;;SY)(A;;GA;;;" + user.User.Sid.String() + ")(A;;GA;;;" + sid.String() + ")")
	if err != nil {
		return nil, err
	}
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	return sa, nil
}

// PipeSecurity returns the access list (SDDL) of a named pipe that this
// process serves to the user's processes: for the user and, if the process
// is confined, for its own SIDs too, which it needs to make the pipe's
// instances (Windows checks its restricting SIDs as well). Other
// containers' processes do not have those SIDs, and cannot open the pipe.
func PipeSecurity() (string, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", err
	}
	sddl := "D:P(A;;GA;;;" + user.User.Sid.String() + ")"
	if own, err := ownSIDs(sidDir); err == nil {
		for _, s := range own {
			sddl += "(A;;GA;;;" + s.String() + ")"
		}
	}
	return sddl, nil
}
