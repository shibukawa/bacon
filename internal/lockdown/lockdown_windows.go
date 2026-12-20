package lockdown

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Status is what Apply could put in place.
type Status struct {
	Files      bool // reaches only files that it was given, and those that all users may read
	Privileges int  // given up
	NoChildren bool // cannot start programs
	Images     bool // no DLLs from the network or of low integrity, none injected
}

func (s Status) String() string {
	return fmt.Sprintf("files: %v, %d privileges less, no programs: %v, no foreign DLLs: %v", s.Files, s.Privileges, s.NoChildren, s.Images)
}

// PROCESS_MITIGATION_POLICY, and the bits of the policies.
const (
	extensionPointPolicy = 6
	imageLoadPolicy      = 10
	childProcessPolicy   = 13

	disableExtensionPoints    = 1 << 0
	noRemoteImages            = 1 << 0
	noLowMandatoryLabelImages = 1 << 1
	noChildProcessCreation    = 1 << 0
	sePrivilegeRemoved        = 4
)

// given are the privileges that a process of an administrator may have (most
// of them disabled, but it could enable them) and that reach beyond what the
// user's files and processes are.
var given = []string{
	"SeAssignPrimaryTokenPrivilege", "SeBackupPrivilege", "SeCreateTokenPrivilege", "SeDebugPrivilege",
	"SeDelegateSessionUserImpersonatePrivilege", "SeImpersonatePrivilege", "SeLoadDriverPrivilege",
	"SeManageVolumePrivilege", "SeRelabelPrivilege", "SeRemoteShutdownPrivilege", "SeRestorePrivilege",
	"SeSecurityPrivilege", "SeShutdownPrivilege", "SeSystemEnvironmentPrivilege", "SeTakeOwnershipPrivilege",
	"SeTcbPrivilege", "SeTrustedCredManAccessPrivilege", "SeUndockPrivilege",
}

var setPolicy = windows.NewLazySystemDLL("kernel32.dll").NewProc("SetProcessMitigationPolicy")

func mitigate(policy uintptr, flags uint32) error {
	if r, _, err := setPolicy.Call(policy, uintptr(unsafe.Pointer(&flags)), unsafe.Sizeof(flags)); r == 0 {
		return fmt.Errorf("SetProcessMitigationPolicy %d: %w", policy, err)
	}
	return nil
}

// Apply takes away what it can, for the rest of the process's life. Of p
// only Exec matters: the files that the process reaches are limited since its
// start, or not at all (Prepare).
func Apply(p Policy) (Status, error) {
	st := Status{Files: Confined()}
	var errs []error
	n, err := dropPrivileges()
	st.Privileges = n
	errs = append(errs, err)
	if err := mitigate(extensionPointPolicy, disableExtensionPoints); err != nil {
		errs = append(errs, err)
	} else if err := mitigate(imageLoadPolicy, noRemoteImages|noLowMandatoryLabelImages); err != nil {
		errs = append(errs, err)
	} else {
		st.Images = true
	}
	if !p.Exec {
		if err := mitigate(childProcessPolicy, noChildProcessCreation); err != nil {
			errs = append(errs, err)
		} else {
			st.NoChildren = true
		}
	}
	return st, errors.Join(errs...)
}

func dropPrivileges() (int, error) {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &tok); err != nil {
		return 0, fmt.Errorf("OpenProcessToken: %w", err)
	}
	defer tok.Close()
	has, err := privileges(tok)
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, name := range given {
		var luid windows.LUID
		if windows.LookupPrivilegeValue(nil, windows.StringToUTF16Ptr(name), &luid) != nil || !has[luid] {
			continue // not known to this Windows, or not ours
		}
		tp := windows.Tokenprivileges{PrivilegeCount: 1}
		tp.Privileges[0] = windows.LUIDAndAttributes{Luid: luid, Attributes: sePrivilegeRemoved}
		if err := windows.AdjustTokenPrivileges(tok, false, &tp, 0, nil, nil); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		n++
	}
	return n, errors.Join(errs...)
}

// privileges returns those that tok has, enabled or not.
func privileges(tok windows.Token) (map[windows.LUID]bool, error) {
	var n uint32
	windows.GetTokenInformation(tok, windows.TokenPrivileges, nil, 0, &n)
	if n == 0 {
		return nil, errors.New("GetTokenInformation: no privileges")
	}
	b := make([]uint64, n/8+1)
	if err := windows.GetTokenInformation(tok, windows.TokenPrivileges, (*byte)(unsafe.Pointer(&b[0])), n, &n); err != nil {
		return nil, fmt.Errorf("GetTokenInformation: %w", err)
	}
	has := map[windows.LUID]bool{}
	for _, p := range (*windows.Tokenprivileges)(unsafe.Pointer(&b[0])).AllPrivileges() {
		has[p.Luid] = true
	}
	return has, nil
}
