package localnames

import (
	"bytes"
	"encoding/pem"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Linux has no store for a user alone. Commands and libraries read one for
// the whole system, which takes an administrator. Chrome and Firefox do not
// look there and have databases of their own (NSS), in the user's home, which
// the program certutil changes if it is installed.

const (
	anchorFile = "bacon-ca.crt"
	nssName    = "bacon local CA"
)

// anchorStores are where distributions keep certificates that were added, and
// the command that takes them over: Debian, Fedora and Arch.
var anchorStores = []struct {
	dir    string
	update []string
}{
	{"/usr/local/share/ca-certificates", []string{"update-ca-certificates", "--fresh"}},
	{"/etc/pki/ca-trust/source/anchors", []string{"update-ca-trust", "extract"}},
	{"/etc/ca-certificates/trust-source/anchors", []string{"trust", "extract-compat"}},
}

// anchorScript adds or removes the file of the authority.
const anchorScript = `set -e
file=$1 from=$2
shift 2
if [ -n "$from" ]; then install -m 644 "$from" "$file"; else rm -f "$file"; fi
"$@" >/dev/null`

// anchorStore returns the file for bacon's authority and the command of this
// distribution.
func anchorStore() (file string, update []string, err error) {
	for _, s := range anchorStores {
		if _, err := exec.LookPath(s.update[0]); err != nil {
			if _, err := os.Stat("/usr/sbin/" + s.update[0]); err != nil { // not on the PATH of users
				continue
			}
		}
		if st, err := os.Stat(s.dir); err == nil && st.IsDir() {
			return filepath.Join(s.dir, anchorFile), s.update, nil
		}
	}
	return "", nil, errors.New("bacon does not know where this distribution keeps the certificates that it trusts")
}

func asPEM(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// Trusted reports whether the system has the authority with the certificate
// der.
func Trusted(der []byte) (bool, error) {
	if len(der) == 0 {
		return false, errors.New("no certificate")
	}
	file, _, err := anchorStore()
	if err != nil {
		return false, err
	}
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return bytes.Equal(b, asPEM(der)), err
}

// Trust lets the system trust the authority, and the browsers of the user as
// far as possible. polkit asks the user first and Trust waits for the answer.
func Trust(der []byte) error {
	if len(der) == 0 {
		return errors.New("no certificate")
	}
	file, update, err := anchorStore()
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "bacon-ca")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	from := filepath.Join(dir, anchorFile)
	if err := os.WriteFile(from, asPEM(der), 0o600); err != nil {
		return err
	}
	if err := runAnchorScript(file, from, update); err != nil {
		return err
	}
	for _, db := range nssDatabases(true) {
		certutil(db, "-D", "-n", nssName) // an older one
		certutil(db, "-A", "-t", "C,,", "-n", nssName, "-i", from)
	}
	return nil
}

// Untrust ends the trust in the authority.
func Untrust(der []byte) error {
	file, update, err := anchorStore()
	if err != nil {
		return err
	}
	if err := runAnchorScript(file, "", update); err != nil {
		return err
	}
	for _, db := range nssDatabases(false) {
		certutil(db, "-D", "-n", nssName)
	}
	return nil
}

func runAnchorScript(file, from string, update []string) error {
	err := RunAsAdmin("/bin/sh", append([]string{"-c", anchorScript, "sh", file, from}, update...)...)
	if errors.Is(err, ErrRefused) {
		return ErrDeclined
	}
	return err
}

// nssDatabases are the directories with the certificates of Chrome and of the
// profiles of Firefox. create makes the one of Chrome, which is not there
// until something is added.
func nssDatabases(create bool) []string {
	if _, err := exec.LookPath("certutil"); err != nil {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	var out []string
	chrome := filepath.Join(home, ".pki/nssdb")
	if _, err := os.Stat(filepath.Join(chrome, "cert9.db")); err == nil {
		out = append(out, chrome)
	} else if create && os.MkdirAll(chrome, 0o700) == nil && certutil(chrome, "-N", "--empty-password") == nil {
		out = append(out, chrome)
	}
	for _, p := range []string{".mozilla/firefox", ".config/mozilla/firefox", "snap/firefox/common/.mozilla/firefox", ".var/app/org.mozilla.firefox/.mozilla/firefox"} {
		dbs, _ := filepath.Glob(filepath.Join(home, p, "*/cert9.db"))
		for _, db := range dbs {
			out = append(out, filepath.Dir(db))
		}
	}
	return out
}

func certutil(db string, args ...string) error {
	out, err := exec.Command("certutil", append([]string{"-d", "sql:" + db}, args...)...).CombinedOutput()
	if err != nil {
		return errors.New(strings.TrimSpace(string(out)))
	}
	return nil
}
