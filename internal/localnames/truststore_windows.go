package localnames

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The certificates that the user's programs trust are in the store "Root" of
// the user. Changing it needs no administrator, but Windows shows the user a
// question of its own about every certificate that is added or removed.

const certEncoding = windows.X509_ASN_ENCODING | windows.PKCS_7_ASN_ENCODING

// inRoot calls f with the user's store of trusted authorities and with der
// as a certificate in memory.
func inRoot(der []byte, f func(store windows.Handle, cert *windows.CertContext) error) error {
	if len(der) == 0 {
		return errors.New("no certificate")
	}
	name, _ := windows.UTF16PtrFromString("ROOT")
	store, err := windows.CertOpenSystemStore(0, name)
	if err != nil {
		return err
	}
	defer windows.CertCloseStore(store, 0)
	cert, err := windows.CertCreateCertificateContext(certEncoding, &der[0], uint32(len(der)))
	if err != nil {
		return err
	}
	defer windows.CertFreeCertificateContext(cert)
	return f(store, cert)
}

// find returns the certificate as the store has it, or nil.
func find(store windows.Handle, cert *windows.CertContext) *windows.CertContext {
	found, _ := windows.CertFindCertificateInStore(store, certEncoding, 0, windows.CERT_FIND_EXISTING, unsafe.Pointer(cert), nil)
	return found
}

// Trusted reports whether Windows trusts the authority with the certificate
// der for the user.
func Trusted(der []byte) (bool, error) {
	var ok bool
	err := inRoot(der, func(store windows.Handle, cert *windows.CertContext) error {
		if found := find(store, cert); found != nil {
			windows.CertFreeCertificateContext(found)
			ok = true
		}
		return nil
	})
	return ok, err
}

// refused turns the error of a question that the user answered with no into
// ErrDeclined.
func refused(err error) error {
	if errors.Is(err, windows.ERROR_CANCELLED) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return ErrDeclined
	}
	return err
}

// ErrDeclined is returned if the user answered Windows' question about the
// certificate with no.
var ErrDeclined = errors.New("Windows did not change the trusted certificates: its question was answered with no, or this PC does not allow it")

// Trust lets Windows trust the authority for the user. Windows asks the user
// first and Trust waits for the answer.
func Trust(der []byte) error {
	return inRoot(der, func(store windows.Handle, cert *windows.CertContext) error {
		return refused(windows.CertAddCertificateContextToStore(store, cert, windows.CERT_STORE_ADD_REPLACE_EXISTING, nil))
	})
}

// Untrust ends the trust in the authority. Windows asks the user first.
func Untrust(der []byte) error {
	return inRoot(der, func(store windows.Handle, cert *windows.CertContext) error {
		found := find(store, cert)
		if found == nil {
			return nil
		}
		return refused(windows.CertDeleteCertificateFromStore(found)) // frees found
	})
}
