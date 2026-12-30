package container

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// leInt reads little-endian words as a number.
func leInt(b []byte) *big.Int {
	be := make([]byte, len(b))
	for i := range b {
		be[len(b)-1-i] = b[i]
	}
	return new(big.Int).SetBytes(be)
}

// TestADBPublicKey: the key adb would write in adbkey.pub (checked once
// against adb keygen's), made from its private key.
func TestADBPublicKey(t *testing.T) {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(k)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "adbkey"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600)
	t.Setenv("ANDROID_USER_HOME", dir)
	line := HostADBKeys()
	enc, _, ok := strings.Cut(strings.TrimSpace(line), " ")
	if !ok {
		t.Fatalf("no comment: %q", line)
	}
	b, err := base64.StdEncoding.DecodeString(enc)
	if err != nil || len(b) != 524 {
		t.Fatalf("%d bytes, %v", len(b), err)
	}
	le := binary.LittleEndian
	if le.Uint32(b) != 64 || le.Uint32(b[520:]) != 65537 {
		t.Errorf("words %d, exponent %d", le.Uint32(b), le.Uint32(b[520:]))
	}
	if n := leInt(b[8:264]); n.Cmp(k.N) != 0 {
		t.Error("modulus")
	}
	if n0 := uint32(k.N.Uint64()) * le.Uint32(b[4:]); n0 != 0xffffffff {
		t.Errorf("n0inv: n[0]·n0inv = %#x, want -1", n0)
	}
	rr := new(big.Int).Lsh(big.NewInt(1), 4096)
	if rr.Mod(rr, k.N).Cmp(leInt(b[264:520])) != 0 {
		t.Error("R² mod n")
	}
	// adbkey.pub, where adb wrote it, is taken as it is.
	os.WriteFile(filepath.Join(dir, "adbkey.pub"), []byte("QUJD user@host\n"), 0o644)
	if got := HostADBKeys(); got != "QUJD user@host\n" {
		t.Errorf("adbkey.pub: %q", got)
	}
}
