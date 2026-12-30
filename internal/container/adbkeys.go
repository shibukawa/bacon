package container

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
)

// adbKeysPath is where adbd looks for the keys of the computers that it
// lets in without asking, besides /data/misc/adb/adb_keys (which a fresh
// /data does not have). Images of user builds link it into /product.
const adbKeysPath = "/adb_keys"

// HostADBKeys is the public key of the host's adb, for adbd to let it in
// without asking, as the SDK's emulator has it: images that are user builds
// (Google Play's) have ro.adb.secure=1. It is adbkey.pub in
// $ANDROID_USER_HOME (else ~/.android), or made from adbkey, which adb
// does not always write it beside. "" if the host's adb has no key yet:
// adbd then asks on the screen.
func HostADBKeys() string {
	dir := os.Getenv("ANDROID_USER_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".android")
	}
	if b, err := os.ReadFile(filepath.Join(dir, "adbkey.pub")); err == nil {
		if key := strings.TrimSpace(string(b)); key != "" && !strings.ContainsAny(key, "\n\r") {
			return key + "\n"
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, "adbkey"))
	if err != nil {
		return ""
	}
	key, err := adbPublicKey(b)
	if err != nil {
		return ""
	}
	return key + " bacon\n"
}

// adbPublicKey is the public half of adb's private key (PEM), as adb writes
// it in adbkey.pub: base64 of the RSAPublicKey of Android's libcrypto_utils
// (the modulus and R² mod it in 32-bit words, little end first, with
// -1/n[0] mod 2³² for Montgomery's multiplication).
func adbPublicKey(pemKey []byte) (string, error) {
	blk, _ := pem.Decode(pemKey)
	if blk == nil {
		return "", errNotADBKey
	}
	var k *rsa.PrivateKey
	if p, err := x509.ParsePKCS8PrivateKey(blk.Bytes); err == nil {
		k, _ = p.(*rsa.PrivateKey)
	} else if p, err := x509.ParsePKCS1PrivateKey(blk.Bytes); err == nil {
		k = p
	}
	if k == nil || k.N.BitLen() != 2048 {
		return "", errNotADBKey
	}
	const words = 2048 / 32
	n := k.N
	b32 := new(big.Int).Lsh(big.NewInt(1), 32)
	n0inv := new(big.Int).ModInverse(new(big.Int).Mod(n, b32), b32)
	if n0inv == nil {
		return "", errNotADBKey
	}
	n0inv.Sub(b32, n0inv)
	rr := new(big.Int).Lsh(big.NewInt(1), 2*2048)
	rr.Mod(rr, n)
	out := make([]byte, 0, 4+4+2*4*words+4)
	out = binary.LittleEndian.AppendUint32(out, words)
	out = binary.LittleEndian.AppendUint32(out, uint32(n0inv.Uint64()))
	out = appendWords(out, n, words)
	out = appendWords(out, rr, words)
	out = binary.LittleEndian.AppendUint32(out, uint32(k.E))
	return base64.StdEncoding.EncodeToString(out), nil
}

// appendWords appends x as words little-endian 32-bit words, the least
// significant first.
func appendWords(b []byte, x *big.Int, words int) []byte {
	be := x.FillBytes(make([]byte, 4*words))
	for i := len(be) - 1; i >= 0; i-- {
		b = append(b, be[i])
	}
	return b
}

type adbKeyError struct{}

func (adbKeyError) Error() string { return "not an adb key (RSA 2048, PEM)" }

var errNotADBKey error = adbKeyError{}

// writeADBKeys gives adbd the host's key (Spec.ADBKeys).
func (c *Container) writeADBKeys() {
	if !c.Spec.Android || c.Spec.ADBKeys == "" {
		return
	}
	c.K.WriteFile(adbKeysPath, []byte(c.Spec.ADBKeys), 0o644)
}
