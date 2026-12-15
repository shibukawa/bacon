package localnames

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// macOS asks a DNS server of our choice for a domain if /etc/resolver has a
// file named after it. The file can name a port, which is needed: only root
// can listen on port 53 of 127.0.0.1. Any user can read the file; creating and
// removing it needs an administrator.
//
// The port is fixed. It is written into the file, so another port would need
// an administrator again; if another program has it, the page says so.
//
// Programs that resolve names themselves do not read /etc/resolver: dig,
// nslookup, and Go programs built with netgo or run with GODEBUG=netdns=go.
// dscacheutil -q host -a name NAME asks the system.

// Loopback is the address of the DNS server and the router, and the answer
// for all names. macOS has no other loopback address without an
// administrator at every start.
const Loopback = "127.0.0.1"

// DNSPort is the port of the DNS server.
const DNSPort = 15353

// resolverDir has the files of the domains.
var resolverDir = "/etc/resolver"

// resolverFile returns the file for the domain.
func resolverFile(domain string) string { return filepath.Join(resolverDir, domain) }

// resolverContent is the file that sends the names to bacon serve.
func resolverContent() string {
	return fmt.Sprintf("# bacon: containers answer at <name>.%s\nnameserver %s\nport %d\n", Domain, Loopback, DNSPort)
}

// Rule is what macOS has for a domain.
type Rule struct {
	Servers []string // the DNS servers of the file, as address:port; none without a file
	Policy  bool     // always false: there is no Group Policy
}

// ReadRule reads the file for the names below domain.
func ReadRule(domain string) (Rule, error) {
	var r Rule
	b, err := os.ReadFile(resolverFile(domain))
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	var servers []string
	port := "53"
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 2 || strings.HasPrefix(f[0], "#") {
			continue
		}
		switch f[0] {
		case "nameserver":
			servers = append(servers, f[1])
		case "port":
			port = f[1]
		}
	}
	for _, s := range servers {
		r.Servers = append(r.Servers, net.JoinHostPort(s, port))
	}
	return r, nil
}

// Elevated reports whether this process runs as root.
func Elevated() bool { return os.Geteuid() == 0 }

// script returns the shell commands that create or remove the file. The
// cache of the system is cleared as it remembers that the names did not
// exist.
func script(install bool) string {
	file := resolverFile(Domain)
	s := "/bin/rm -f " + file
	if install {
		s = fmt.Sprintf("/bin/mkdir -p %s && /usr/bin/printf '%%s' '%s' > %s && /bin/chmod 644 %s",
			resolverDir, resolverContent(), file, file)
	}
	return s + "; status=$?; " + flushCommands + "; exit $status"
}

// flushCommands clear the cache of names of the system.
var flushCommands = "/usr/bin/dscacheutil -flushcache; /usr/bin/killall -HUP mDNSResponder 2>/dev/null"

// Register creates the file for Domain, or removes it. It needs root.
func Register(install bool) error {
	out, err := exec.Command("/bin/sh", "-c", script(install)).CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return errors.New(msg)
		}
		return err
	}
	return nil
}

// ErrRefused is returned if the user did not give the password of an
// administrator.
var ErrRefused = errors.New("macOS did not get the approval of an administrator")

// appleScript quotes s as a string of AppleScript.
func appleScript(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// adminCommand returns the osascript command that runs a shell script as root
// after macOS asked the user for the password of an administrator.
func adminCommand(script, prompt string) *exec.Cmd {
	return exec.Command("/usr/bin/osascript", "-e",
		"do shell script "+appleScript(script)+" with prompt "+appleScript(prompt)+" with administrator privileges")
}

// RegisterAsAdmin is Register after macOS asked the user for the password of
// an administrator. It runs the commands, not bacon, as root.
func RegisterAsAdmin(install bool) error {
	prompt := "bacon wants to let macOS ask it for names that end in ." + Domain + "."
	if !install {
		prompt = "bacon wants to remove the rule that lets macOS ask it for names that end in ." + Domain + "."
	}
	out, err := adminCommand(script(install), prompt).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(msg, "(-128)") { // User canceled.
			return ErrRefused
		}
		if msg != "" {
			return errors.New(msg)
		}
		return err
	}
	return nil
}
