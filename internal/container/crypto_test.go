package container

import "testing"

// TestGuestCrypto runs testdata/crypto: Go's cryptography with the ARMv8
// instructions that HWCAP announces (executed by internal/a64 on the
// interpreter backend, and for code it cannot map on the stub backends)
// must agree with Go's generic code.
func TestGuestCrypto(t *testing.T) {
	runGuestGo(t, "crypto")
}
