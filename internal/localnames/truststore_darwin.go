package localnames

/*
#cgo LDFLAGS: -framework Security -framework CoreFoundation
#include <Security/Security.h>

// trustSettings returns 1 if the certificate has trust settings in the
// domain, 0 if not, and sets *status otherwise.
static int trustSettings(const void *der, long n, int domain, int *status) {
	CFDataRef data = CFDataCreate(NULL, der, n);
	if (data == NULL) {
		*status = -1;
		return -1;
	}
	SecCertificateRef cert = SecCertificateCreateWithData(NULL, data);
	CFRelease(data);
	if (cert == NULL) {
		*status = -2;
		return -1;
	}
	CFArrayRef settings = NULL;
	OSStatus st = SecTrustSettingsCopyTrustSettings(cert, (SecTrustSettingsDomain)domain, &settings);
	CFRelease(cert);
	if (settings != NULL) {
		CFRelease(settings);
	}
	if (st == errSecItemNotFound) {
		return 0;
	}
	if (st != errSecSuccess) {
		*status = (int)st;
		return -1;
	}
	return 1;
}
*/
import "C"

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unsafe"
)

// The user lets macOS trust the authority in the trust settings of the user,
// with the certificate in the login keychain. That needs no administrator:
// macOS asks for the user's own password. Safari, Chrome, curl and Go
// programs follow these settings.

// Trusted reports whether macOS has trust settings for the authority with the
// certificate der, of the user or of an administrator.
func Trusted(der []byte) (bool, error) {
	if len(der) == 0 {
		return false, errors.New("no certificate")
	}
	for _, domain := range []C.int{C.kSecTrustSettingsDomainUser, C.kSecTrustSettingsDomainAdmin} {
		var status C.int
		switch C.trustSettings(unsafe.Pointer(&der[0]), C.long(len(der)), domain, &status) {
		case 1:
			return true, nil
		case -1:
			return false, fmt.Errorf("the trust settings cannot be read (%d)", int(status))
		}
	}
	return false, nil
}

// ErrDeclined is returned if the user did not give macOS the password to
// change the trust settings.
var ErrDeclined = errors.New("macOS did not change the trusted certificates: its question was answered with cancel")

// loginKeychain is the keychain that gets the certificate.
func loginKeychain() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "Keychains", "login.keychain-db"), nil
}

// security runs the security tool and returns what it says on failure.
var security = func(args ...string) error {
	out, err := exec.Command("/usr/bin/security", args...).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(strings.ToLower(msg), "cancel") {
			return ErrDeclined
		}
		if msg != "" {
			return errors.New(msg)
		}
		return err
	}
	return nil
}

// withFile calls f with der written to a PEM file, which the security tool
// takes.
func withFile(der []byte, f func(path string) error) error {
	if len(der) == 0 {
		return errors.New("no certificate")
	}
	dir, err := os.MkdirTemp("", "bacon-ca")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "bacon-ca.crt")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return err
	}
	return f(path)
}

// trustArgs returns the arguments of the security tool that add the
// certificate to the keychain and trust it as a root for the user.
func trustArgs(keychain, file string) []string {
	return []string{"add-trusted-cert", "-r", "trustRoot", "-k", keychain, file}
}

// untrustArgs returns the arguments that end the trust and those that delete
// the certificate from the keychain.
func untrustArgs(keychain, file string, der []byte) (untrust, del []string) {
	sum := sha1.Sum(der)
	return []string{"remove-trusted-cert", file},
		[]string{"delete-certificate", "-Z", strings.ToUpper(hex.EncodeToString(sum[:])), keychain}
}

// Trust lets macOS trust the authority for the user. macOS asks the user for
// the password first and Trust waits for the answer.
func Trust(der []byte) error {
	kc, err := loginKeychain()
	if err != nil {
		return err
	}
	return withFile(der, func(file string) error { return security(trustArgs(kc, file)...) })
}

// Untrust ends the trust in the authority and deletes its certificate from
// the login keychain. macOS asks the user for the password first.
func Untrust(der []byte) error {
	kc, err := loginKeychain()
	if err != nil {
		return err
	}
	return withFile(der, func(file string) error {
		untrust, del := untrustArgs(kc, file, der)
		if err := security(untrust...); err != nil {
			return err
		}
		security(del...) // it may not be there
		return nil
	})
}
