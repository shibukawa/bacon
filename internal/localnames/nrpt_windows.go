package localnames

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Windows asks a DNS server of our choice for a domain if the Name Resolution
// Policy Table (NRPT) has a rule for it. Rules cannot name a port, and other
// programs with names of their own (kiri) listen on 127.0.0.1:53 and :80, so
// bacon takes the next loopback address. Any user can read the rules; adding
// and removing one needs an administrator.

// Supported says that bacon can register names with this system.
const Supported = true

// System is the name of the system for the user.
const System = "Windows"

// Loopback is the address of the DNS server and the router, and the answer
// for all names.
const Loopback = "127.0.0.2"

const (
	dnsListen  = Loopback + ":53"
	webListen  = Loopback + ":80"
	tlsListen  = Loopback + ":443"
	ruleServer = Loopback // NRPT rules have no port

	webFallback, tlsFallback, portHint = "", "", ""

	adminTerminal = "in a terminal opened as administrator: bacon "
	askingAdmin   = "Windows asks for an administrator. Its question may wait in the taskbar."
	askingTrust   = "Windows asks about the certificate. Its question may be behind other windows."

	// RuleNote and TrustNote are for the settings page.
	RuleNote  = "Windows asks bacon for these names after a rule was added to its name resolution, which takes an administrator once."
	TrustNote = "Windows asks whether to trust, or to stop trusting, the certificate authority of bacon."
	AdminHint = "run it in a terminal opened as administrator"

	listNote = " http://" + Domain + "/ lists them."

	// crlURL is where the certificates of the names say that their
	// revocation is checked. Schannel, and so curl on Windows, rejects a
	// certificate that does not say so (CRYPT_E_NO_REVOCATION_CHECK).
	crlURL = "http://" + Domain + crlPath
)

const (
	localRules  = `SYSTEM\CurrentControlSet\Services\Dnscache\Parameters\DnsPolicyConfig`
	policyRules = `SOFTWARE\Policies\Microsoft\Windows NT\DNSClient\DnsPolicyConfig`
	comment     = "bacon: containers answer at <name>." + Domain
)

// ReadRule finds the rule for the names below domain.
func ReadRule(domain string) (Rule, error) {
	var r Rule
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, policyRules, registry.ENUMERATE_SUB_KEYS); err == nil {
		names, _ := k.ReadSubKeyNames(-1)
		k.Close()
		r.Policy = len(names) > 0
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, localRules, registry.ENUMERATE_SUB_KEYS)
	if errors.Is(err, registry.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	defer k.Close()
	ids, err := k.ReadSubKeyNames(-1)
	if err != nil {
		return r, err
	}
	for _, id := range ids {
		rule, err := registry.OpenKey(k, id, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		spaces, _, _ := rule.GetStringsValue("Name")
		servers, _, _ := rule.GetStringValue("GenericDNSServers")
		rule.Close()
		for _, s := range spaces {
			if strings.EqualFold(s, "."+domain) {
				for _, a := range strings.Split(servers, ";") {
					if a = strings.TrimSpace(a); a != "" {
						r.Servers = append(r.Servers, a)
					}
				}
			}
		}
	}
	return r, nil
}

// Elevated reports whether this process runs as administrator.
func Elevated() bool { return windows.GetCurrentProcessToken().IsElevated() }

// script returns the PowerShell commands that add or remove the rule. A rule
// that is there goes first, so that adding twice leaves one. The cache is
// cleared as it remembers that the names did not exist.
func script(install bool) string {
	s := fmt.Sprintf("Get-DnsClientNrptRule | Where-Object { $_.Namespace -contains '.%s' } | Remove-DnsClientNrptRule -Force; ", Domain)
	if install {
		s += fmt.Sprintf("Add-DnsClientNrptRule -Namespace '.%s' -NameServers '%s' -Comment '%s'; ", Domain, Loopback, comment)
	}
	return "$ErrorActionPreference = 'Stop'; try { " + s + "Clear-DnsClientCache; exit 0 } catch { [Console]::Error.WriteLine($_.Exception.Message); exit 1 }\n"
}

// Register adds the rule for Domain, or removes it. It needs an
// administrator. The commands go to PowerShell's input: not as a file that
// another program could change before it runs, and not encoded on the command
// line, which virus scanners take for an attack.
func Register(install bool) error { return powershell(script(install)) }

// powershell runs commands, which have to end the process with exit.
func powershell(commands string) error {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	cmd := exec.Command(filepath.Join(dir, `WindowsPowerShell\v1.0\powershell.exe`), "-NoProfile", "-NonInteractive", "-Command", "-")
	cmd.Stdin = strings.NewReader(commands)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return errors.New(msg)
		}
		return err
	}
	return nil
}

type shellExecuteInfo struct {
	size       uint32
	mask       uint32
	hwnd       windows.Handle
	verb       *uint16
	file       *uint16
	parameters *uint16
	directory  *uint16
	show       int32
	instApp    windows.Handle
	idList     uintptr
	class      *uint16
	keyClass   windows.Handle
	hotKey     uint32
	monitor    windows.Handle
	process    windows.Handle
}

var shellExecuteEx = windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteExW")

// run starts exe with the verb ("runas" asks for an administrator), waits
// until it ends and returns its exit code.
func run(verb, exe string, args []string) (uint32, error) {
	// ShellExecuteEx may use COM, which belongs to a thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED|windows.COINIT_DISABLE_OLE1DDE); err == nil {
		defer windows.CoUninitialize()
	}
	v, _ := windows.UTF16PtrFromString(verb)
	f, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return 0, err
	}
	p, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(args))
	if err != nil {
		return 0, err
	}
	const noCloseProcess, noAsync, noUI = 0x40, 0x100, 0x400
	info := shellExecuteInfo{mask: noCloseProcess | noAsync | noUI, verb: v, file: f, parameters: p, show: windows.SW_HIDE}
	info.size = uint32(unsafe.Sizeof(info))
	if ok, _, err := shellExecuteEx.Call(uintptr(unsafe.Pointer(&info))); ok == 0 {
		if errors.Is(err, windows.ERROR_CANCELLED) {
			return 0, ErrRefused
		}
		return 0, err
	}
	if info.process == 0 {
		return 0, errors.New("the program did not start")
	}
	defer windows.CloseHandle(info.process)
	if _, err := windows.WaitForSingleObject(info.process, windows.INFINITE); err != nil {
		return 0, err
	}
	var code uint32
	err = windows.GetExitCodeProcess(info.process, &code)
	return code, err
}

// RunAsAdmin runs exe as administrator and waits for it. Windows asks the
// user first. An exit code other than 0 is an error.
func RunAsAdmin(exe string, args ...string) error {
	code, err := run("runas", exe, args)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("it failed with exit code %d", code)
	}
	return nil
}
