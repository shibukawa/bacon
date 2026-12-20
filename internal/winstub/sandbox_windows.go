package winstub

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/shibukawa/bacon/internal/lockdown"
)

// The sandbox of a stub. Guest code runs in the stub as the stub's own
// code: an svc #n other than svc #0, or a branch into ntdll, makes an NT
// system call. Nothing filters those (Windows has no unprivileged system
// call filter), so what they can do is limited instead:
//
//   - a token with no privileges, Low integrity, its groups but Everyone and
//     Users for denying only, and as restricting SIDs RESTRICTED and one of
//     the stub's own (an object must grant one of them too): the stub
//     cannot open the user's files, nor bacon or other stubs, nor anything
//     of a higher integrity (it starts from an image of its own that
//     grants it what the loader needs, image_windows.go);
//   - a job of one process (no children) that ends with bacon, without
//     the desktop, clipboard and the rest of USER;
//   - process mitigations: no win32k, no extension points, no fonts, no
//     images from remote or Low-labeled files, strict handle checks. (The
//     child process policy stops the loader; the job does its part.)
//
// BACON_STUB_SANDBOX_OFF lists the parts to leave out (for diagnosis):
// "token", "job", "mitigations", or "all".
var sandboxOff = strings.Split(os.Getenv("BACON_STUB_SANDBOX_OFF"), ",")

func sandboxed(part string) bool {
	for _, p := range sandboxOff {
		if p == part || p == "all" {
			return false
		}
	}
	return true
}

var (
	procCreateRestrictedToken = modAdvapi32.NewProc("CreateRestrictedToken")
	modAdvapi32               = windows.NewLazySystemDLL("advapi32.dll")
)

const (
	disableMaxPrivilege = 0x1
	luaToken            = 0x4

	// PROCESS_CREATION_MITIGATION_POLICY_*_ALWAYS_ON
	mitStrictHandles     = 1 << 24
	mitWin32kOff         = 1 << 28
	mitExtensionPointOff = 1 << 32
	mitFontOff           = 1 << 48
	mitNoRemoteImages    = 1 << 52
	mitNoLowLabelImages  = 1 << 56
	mitPreferSystem32    = 1 << 60
)

// stubToken returns the token of a stub (see above).
func stubToken() (windows.Token, error) {
	var self windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ASSIGN_PRIMARY|windows.TOKEN_ADJUST_DEFAULT, &self); err != nil {
		return 0, fmt.Errorf("winstub: the process token: %w", err)
	}
	defer self.Close()
	groups, err := self.GetTokenGroups()
	if err != nil {
		return 0, fmt.Errorf("winstub: the token's groups: %w", err)
	}
	user, err := self.GetTokenUser()
	if err != nil {
		return 0, fmt.Errorf("winstub: the token's user: %w", err)
	}
	everyone, err1 := windows.CreateWellKnownSid(windows.WinWorldSid)
	users, err2 := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
	restricted, err3 := windows.CreateWellKnownSid(windows.WinRestrictedCodeSid)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, fmt.Errorf("winstub: well-known SIDs: %v %v %v", err1, err2, err3)
	}
	var deny []windows.SIDAndAttributes
	for _, g := range groups.AllGroups() {
		// The integrity label is not a group (and cannot be denied).
		if g.Attributes&windows.SE_GROUP_INTEGRITY == 0 && !g.Sid.Equals(everyone) && !g.Sid.Equals(users) {
			deny = append(deny, windows.SIDAndAttributes{Sid: g.Sid})
		}
	}
	// The restricting SIDs of a confined process's children are some of its
	// own, so its stubs share the one that it has for them.
	own := lockdown.StubSID()
	if own == nil {
		if own, err = randomSID(); err != nil {
			return 0, err
		}
	}
	t, err := restrictedToken(self, deny, []windows.SIDAndAttributes{{Sid: own}, {Sid: restricted}})
	if err != nil {
		return 0, err
	}
	// What the stub creates (the loader opens some of it again) is for it
	// and bacon only.
	if err := setDefaultDACL(t, own, user.User.Sid); err != nil {
		t.Close()
		return 0, err
	}
	return t, nil
}

// restrictedToken returns a Low integrity token from t without privileges,
// with the SIDs of deny for denying only, and the restricting SIDs of
// restrict.
func restrictedToken(t windows.Token, deny, restrict []windows.SIDAndAttributes) (windows.Token, error) {
	var r windows.Token
	ok, _, e := procCreateRestrictedToken.Call(uintptr(t), disableMaxPrivilege|luaToken,
		uintptr(len(deny)), uintptr(unsafe.Pointer(unsafe.SliceData(deny))), 0, 0,
		uintptr(len(restrict)), uintptr(unsafe.Pointer(unsafe.SliceData(restrict))),
		uintptr(unsafe.Pointer(&r)))
	if ok == 0 {
		return 0, fmt.Errorf("winstub: CreateRestrictedToken: %w", e)
	}
	low, err := windows.CreateWellKnownSid(windows.WinLowLabelSid)
	if err != nil {
		r.Close()
		return 0, err
	}
	label := windows.Tokenmandatorylabel{Label: windows.SIDAndAttributes{Sid: low, Attributes: windows.SE_GROUP_INTEGRITY}}
	if err := windows.SetTokenInformation(r, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&label)), uint32(unsafe.Sizeof(label))+uint32(low.Len())); err != nil {
		r.Close()
		return 0, fmt.Errorf("winstub: the stub's integrity level: %w", err)
	}
	return r, nil
}

// setDefaultDACL gives t a default DACL that grants everything to sids
// and SYSTEM.
func setDefaultDACL(t windows.Token, sids ...*windows.SID) error {
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return err
	}
	var ea []windows.EXPLICIT_ACCESS
	for _, sid := range append(sids, system) {
		ea = append(ea, windows.EXPLICIT_ACCESS{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.GRANT_ACCESS,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(sid),
			},
		})
	}
	acl, err := windows.ACLFromEntries(ea, nil)
	if err != nil {
		return fmt.Errorf("winstub: the stub's default DACL: %w", err)
	}
	const tokenDefaultDacl = 6
	d := struct{ acl *windows.ACL }{acl}
	if err := windows.SetTokenInformation(t, tokenDefaultDacl, (*byte)(unsafe.Pointer(&d)), uint32(unsafe.Sizeof(d))); err != nil {
		return fmt.Errorf("winstub: the stub's default DACL: %w", err)
	}
	return nil
}

// randomSID returns S-1-9-x-y-z-w with random x to w (the resource manager
// authority, which nothing grants anything to).
func randomSID() (*windows.SID, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	var sid *windows.SID
	auth := windows.SidIdentifierAuthority{Value: [6]byte{0, 0, 0, 0, 0, 9}}
	if err := windows.AllocateAndInitializeSid(&auth, 4, le.Uint32(b[0:]), le.Uint32(b[4:]), le.Uint32(b[8:]), le.Uint32(b[12:]), 0, 0, 0, 0, &sid); err != nil {
		return nil, fmt.Errorf("winstub: a SID for the stub: %w", err)
	}
	return sid, nil
}

// stubJob returns a job for one stub (see above).
func stubJob() (windows.Handle, error) {
	j, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("winstub: CreateJobObject: %w", err)
	}
	var lim windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	lim.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_ACTIVE_PROCESS | windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	lim.BasicLimitInformation.ActiveProcessLimit = 1
	if _, err := windows.SetInformationJobObject(j, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&lim)), uint32(unsafe.Sizeof(lim))); err != nil {
		windows.CloseHandle(j)
		return 0, fmt.Errorf("winstub: job limits: %w", err)
	}
	ui := windows.JOBOBJECT_BASIC_UI_RESTRICTIONS{UIRestrictionsClass: windows.JOB_OBJECT_UILIMIT_DESKTOP | windows.JOB_OBJECT_UILIMIT_DISPLAYSETTINGS |
		windows.JOB_OBJECT_UILIMIT_EXITWINDOWS | windows.JOB_OBJECT_UILIMIT_GLOBALATOMS | windows.JOB_OBJECT_UILIMIT_HANDLES |
		windows.JOB_OBJECT_UILIMIT_READCLIPBOARD | windows.JOB_OBJECT_UILIMIT_SYSTEMPARAMETERS | windows.JOB_OBJECT_UILIMIT_WRITECLIPBOARD}
	if _, err := windows.SetInformationJobObject(j, windows.JobObjectBasicUIRestrictions, uintptr(unsafe.Pointer(&ui)), uint32(unsafe.Sizeof(ui))); err != nil {
		windows.CloseHandle(j)
		return 0, fmt.Errorf("winstub: job UI restrictions: %w", err)
	}
	return j, nil
}

// stubAttrs returns the attributes of a stub's creation: its mitigations.
func stubAttrs() (*windows.ProcThreadAttributeListContainer, func(), error) {
	al, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return nil, nil, err
	}
	keep := new([2]uint64)
	keep[0] = mitStrictHandles | mitWin32kOff | mitExtensionPointOff | mitFontOff | mitNoRemoteImages | mitNoLowLabelImages | mitPreferSystem32
	if err := al.Update(windows.PROC_THREAD_ATTRIBUTE_MITIGATION_POLICY, unsafe.Pointer(keep), 16); err != nil {
		al.Delete()
		return nil, nil, fmt.Errorf("winstub: mitigation attribute: %w", err)
	}
	return al, func() { _ = keep; al.Delete() }, nil
}
