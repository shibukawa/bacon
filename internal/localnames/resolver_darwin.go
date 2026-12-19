package localnames

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// macOS asks a DNS server of our choice for a domain if /etc/resolver has a
// file named after it. The file can name a port, and only administrators may
// listen on port 53, so the server listens on a port of its own. Anyone can
// read the file; adding and removing it needs an administrator.
//
// Programs that are not administrators may listen on ports below 1024 only on
// all addresses, so the router listens on *:80 and *:443 and turns away
// connections from other machines (loopbackOnly). Only 127.0.0.1 is on lo0,
// which is therefore the answer for all names.

// Supported says that bacon can register names with this system.
const Supported = true

// System is the name of the system for the user.
const System = "macOS"

// Loopback is the answer for all names.
const Loopback = "127.0.0.1"

// DNSPort is where the DNS server listens. It is written into the file in
// /etc/resolver, so changing it needs the administrator again.
const DNSPort = 15353

const (
	webListen = "0.0.0.0:80"
	tlsListen = "0.0.0.0:443"

	webFallback, tlsFallback, portHint = "", "", ""

	adminTerminal = "in a terminal: sudo bacon "
	askingAdmin   = "macOS asks for an administrator: a password or Touch ID."
	askingTrust   = "macOS asks for your password or Touch ID to change the certificates that it trusts."

	// RuleNote and TrustNote are for the settings page.
	RuleNote  = "macOS asks bacon for these names after a file was put into /etc/resolver, which takes an administrator (a password or Touch ID) once. bacon listens on ports 80 and 443 for this machine alone."
	TrustNote = "macOS asks for your password or Touch ID to trust, or to stop trusting, the certificate authority of bacon."
	AdminHint = "run it with sudo"

	// macOS asks only mDNS for names of two labels below .local, like
	// bacon.local, so the list of the names cannot be opened there.
	listNote = ""
	crlURL   = "" // bacon.local itself is not found; nothing on macOS asks
)

var (
	dnsListen  = net.JoinHostPort(Loopback, fmt.Sprint(DNSPort))
	ruleServer = dnsListen
)

// resolverDir is where the files for the domains are.
const resolverDir = "/etc/resolver"

// ReadRule reads the file for domain. Its servers carry the port.
func ReadRule(domain string) (Rule, error) { return readResolver(filepath.Join(resolverDir, domain)) }

func readResolver(path string) (Rule, error) {
	var r Rule
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	defer f.Close()
	var servers []string
	port := "53"
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		switch fields[0] {
		case "nameserver":
			servers = append(servers, fields[1])
		case "port":
			port = fields[1]
		}
	}
	for _, s := range servers {
		r.Servers = append(r.Servers, net.JoinHostPort(s, port))
	}
	return r, sc.Err()
}

// Elevated reports whether this process runs as administrator.
func Elevated() bool { return os.Geteuid() == 0 }

// Register puts the file for Domain into /etc/resolver, or removes it. It
// needs an administrator.
func Register(install bool) error {
	path := filepath.Join(resolverDir, Domain)
	if install {
		if err := os.MkdirAll(resolverDir, 0o755); err != nil {
			return err
		}
		body := fmt.Sprintf("# bacon: containers answer at <name>.%s\nnameserver %s\nport %d\n", Domain, Loopback, DNSPort)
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
	} else if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// The cache remembers that the names did not exist.
	exec.Command("/usr/bin/dscacheutil", "-flushcache").Run()
	exec.Command("/usr/bin/killall", "-HUP", "mDNSResponder").Run()
	return nil
}

// adminScript runs the program of its first argument with the others as
// administrator. macOS asks the user for a password or Touch ID. The
// arguments reach the shell quoted by AppleScript itself.
const adminScript = `on run argv
	set cmd to ""
	repeat with a in argv
		set cmd to cmd & quoted form of (a as text) & " "
	end repeat
	do shell script cmd with prompt "bacon wants to change how this Mac finds the names of containers." with administrator privileges
end run`

// RunAsAdmin runs exe as administrator and waits for it. macOS asks the user
// first. An exit code other than 0 is an error.
func RunAsAdmin(exe string, args ...string) error {
	cmd := exec.Command("/usr/bin/osascript", append([]string{"-e", adminScript, exe}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(msg, "(-128)") { // userCanceledErr
			return ErrRefused
		}
		if msg != "" {
			return errors.New(msg)
		}
		return err
	}
	return nil
}
