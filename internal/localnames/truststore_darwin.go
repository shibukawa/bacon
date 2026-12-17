package localnames

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// The certificates that the user's programs trust are those of the system and
// those with trust settings of the user. bacon's authority goes into the
// login keychain with trust settings for SSL alone. Changing the trust
// settings needs no administrator, but macOS asks the user for a password or
// Touch ID every time.

const security = "/usr/bin/security"

// loginKeychain is the user's keychain for the certificate.
func loginKeychain() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "Keychains", "login.keychain-db"), nil
}

func fingerprint(der []byte) string {
	sum := sha1.Sum(der)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// Trusted reports whether the user's trust settings have the authority with
// the certificate der.
func Trusted(der []byte) (bool, error) {
	if len(der) == 0 {
		return false, errors.New("no certificate")
	}
	dir, err := os.MkdirTemp("", "bacon-trust")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "trust.plist")
	out, err := exec.Command(security, "trust-settings-export", file).CombinedOutput()
	if err != nil {
		if strings.Contains(string(out), "No Trust Settings") {
			return false, nil
		}
		return false, errors.New(strings.TrimSpace(string(out)))
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return false, err
	}
	// The trust list is keyed by the SHA-1 of the certificates.
	return bytes.Contains(b, []byte("<key>"+fingerprint(der)+"</key>")), nil
}

// withFile calls f with der in a PEM file.
func withFile(der []byte, f func(file string) error) error {
	if len(der) == 0 {
		return errors.New("no certificate")
	}
	dir, err := os.MkdirTemp("", "bacon-ca")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "bacon-ca.crt")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		return err
	}
	return f(file)
}

// securityCmd runs the program security and turns a question answered with
// no into ErrDeclined.
func securityCmd(args ...string) error {
	out, err := exec.Command(security, args...).CombinedOutput()
	if err == nil {
		return nil
	}
	msg := strings.TrimSpace(string(out))
	if strings.Contains(msg, "canceled") || strings.Contains(msg, "cancelled") || strings.Contains(msg, "authorization was denied") {
		return ErrDeclined
	}
	if msg == "" {
		return err
	}
	return errors.New(msg)
}

// Trust lets macOS trust the authority for SSL, for the user. macOS asks the
// user first and Trust waits for the answer.
func Trust(der []byte) error {
	keychain, err := loginKeychain()
	if err != nil {
		return err
	}
	return withFile(der, func(file string) error {
		return securityCmd("add-trusted-cert", "-r", "trustRoot", "-p", "ssl", "-k", keychain, file)
	})
}

// Untrust ends the trust in the authority and removes it from the keychain.
// macOS asks the user first.
func Untrust(der []byte) error {
	if ok, err := Trusted(der); err != nil {
		return err
	} else if ok {
		if err := withFile(der, func(file string) error { return securityCmd("remove-trusted-cert", file) }); err != nil {
			return err
		}
	}
	keychain, err := loginKeychain()
	if err != nil {
		return err
	}
	// Without trust settings the certificate in the keychain does nothing;
	// it is removed so that nothing of bacon is left.
	// It may not be there, which is fine.
	exec.Command(security, "delete-certificate", "-Z", fingerprint(der), keychain).Run()
	return nil
}
