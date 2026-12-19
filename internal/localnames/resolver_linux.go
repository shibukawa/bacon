package localnames

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// On Linux systemd-resolved can leave a domain to a DNS server of our choice,
// at any port: since systemd 258 a file in /etc/systemd/dns-delegate.d does
// it (systemd.dns-delegate(5)). Anyone can read the file; adding and removing
// it needs an administrator. Older versions only have a global list of DNS
// servers, which then get queries for other names too, so they are left
// alone (docs/local-dns.md, 4.4).
//
// Only administrators may listen on ports below 1024, unless the system is
// set up otherwise, so the router takes other ports where it has to.

// Supported says that bacon can register names with this system. Register
// reports the systems that cannot do it.
const Supported = true

// System is the name of the system for the user.
const System = "Linux"

// Loopback is the answer for all names.
const Loopback = "127.0.0.1"

// DNSPort is where the DNS server listens. It is written into the file for
// systemd-resolved, so changing it needs the administrator again.
const DNSPort = 15353

const (
	webListen = "127.0.0.1:80"
	tlsListen = "127.0.0.1:443"
	// For users who may not listen on those.
	webFallback = "127.0.0.1:18080"
	tlsFallback = "127.0.0.1:18443"

	adminTerminal = "in a terminal: sudo bacon "
	askingAdmin   = "Linux asks for the password of an administrator."
	askingTrust   = "Linux asks for the password of an administrator to change the certificates that it trusts."

	// RuleNote and TrustNote are for the settings page.
	RuleNote = "systemd-resolved (systemd 258 or newer) asks bacon for these names after a file was put into /etc/systemd/dns-delegate.d, which takes the password of an administrator once. " +
		"Where bacon may not listen on ports 80 and 443, the addresses have the ports 18080 and 18443."
	TrustNote = "Linux asks for the password of an administrator to trust, or to stop trusting, the certificate authority of bacon. " +
		"Chrome and Firefox have certificates of their own: bacon adds it there if the program certutil is installed (package libnss3-tools or nss-tools)."
	AdminHint = "run it with sudo"

	// nss-mdns asks only mDNS for names of two labels below .local.
	listNote = ""
	crlURL   = ""

	portHint = " Ports below 1024 are for administrators here. To let bacon, and every other program, use ports from 80 on: sudo sysctl net.ipv4.ip_unprivileged_port_start=80, and restart bacon serve."
)

var (
	dnsListen  = net.JoinHostPort(Loopback, strconv.Itoa(DNSPort))
	ruleServer = dnsListen
)

// delegateDir is where the files for the domains are.
const delegateDir = "/etc/systemd/dns-delegate.d"

const delegateFile = "bacon.dns-delegate"

// ReadRule reads bacon's file. It is the only one that is looked at: others
// cannot be told from what the user wants.
func ReadRule(domain string) (Rule, error) {
	return readDelegate(filepath.Join(delegateDir, delegateFile), domain)
}

func readDelegate(path, domain string) (Rule, error) {
	var r Rule
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	ours := false
	var servers []string
	for line := range strings.Lines(string(b)) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch strings.TrimSpace(k) {
		case "DNS":
			servers = append(servers, strings.Fields(v)...)
		case "Domains":
			for _, d := range strings.Fields(v) {
				ours = ours || strings.TrimPrefix(d, "~") == domain
			}
		}
	}
	if ours {
		r.Servers = servers
	}
	return r, nil
}

// Elevated reports whether this process runs as administrator.
func Elevated() bool { return os.Geteuid() == 0 }

// Register puts bacon's file into dns-delegate.d, or removes it. It needs an
// administrator.
func Register(install bool) error {
	path := filepath.Join(delegateDir, delegateFile)
	if install {
		if err := canDelegate(); err != nil {
			return err
		}
		if err := writeDelegate(path); err != nil {
			return err
		}
	} else if err := os.Remove(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if out, err := exec.Command("systemctl", "reload", "systemd-resolved").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl reload systemd-resolved: %w %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func writeDelegate(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	body := fmt.Sprintf("# bacon: containers answer at <name>.%s\n[Delegate]\nDNS=%s\nDomains=~%s\n", Domain, ruleServer, Domain)
	// Written whole into a new file and renamed, so that the system never
	// reads half of it.
	tmp := path + ".bacon-tmp"
	if err := os.WriteFile(tmp, []byte(body), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// canDelegate reports why this system cannot leave the names to bacon.
func canDelegate() error {
	out, err := exec.Command("systemctl", "--version").Output()
	if err != nil {
		return errors.New("this system does not run systemd, whose systemd-resolved is needed for the names")
	}
	if v := systemdVersion(string(out)); v < 258 {
		return fmt.Errorf("systemd-resolved can leave a domain to bacon since systemd 258, and this is %d", v)
	}
	if exec.Command("systemctl", "--quiet", "is-active", "systemd-resolved").Run() != nil {
		return errors.New("systemd-resolved does not run here; it is needed for the names")
	}
	resolv, _ := os.ReadFile("/etc/resolv.conf")
	nsswitch, _ := os.ReadFile("/etc/nsswitch.conf")
	if !asksResolved(string(resolv), string(nsswitch)) {
		return errors.New("programs here do not ask systemd-resolved: /etc/resolv.conf has other DNS servers than 127.0.0.53")
	}
	return nil
}

// systemdVersion reads the number in "systemd 259 (259.5-0ubuntu3)".
func systemdVersion(s string) int {
	f := strings.Fields(s)
	if len(f) < 2 {
		return 0
	}
	n, _ := strconv.Atoi(f[1])
	return n
}

// asksResolved reports whether the C library gets to systemd-resolved: through
// its stub in resolv.conf, or with nss-resolve.
func asksResolved(resolv, nsswitch string) bool {
	for line := range strings.Lines(resolv) {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "nameserver" && (f[1] == "127.0.0.53" || f[1] == "127.0.0.54") {
			return true
		}
	}
	for line := range strings.Lines(nsswitch) {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "hosts:"); ok {
			for _, f := range strings.Fields(rest) {
				if f == "resolve" {
					return true
				}
			}
		}
	}
	return false
}

// RunAsAdmin runs exe as administrator and waits for it. polkit asks the user
// first. An exit code other than 0 is an error.
func RunAsAdmin(exe string, args ...string) error {
	if Elevated() {
		return adminResult(exec.Command(exe, args...).CombinedOutput())
	}
	pkexec, err := exec.LookPath("pkexec")
	if err != nil {
		return errors.New("pkexec, which asks for an administrator, is not installed")
	}
	out, err := exec.Command(pkexec, append([]string{exe}, args...)...).CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 126 { // the dialog was closed
		return ErrRefused
	}
	return adminResult(out, err)
}

func adminResult(out []byte, err error) error {
	if msg := strings.TrimSpace(string(out)); err != nil && msg != "" {
		return errors.New(msg)
	}
	return err
}
