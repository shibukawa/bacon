// Command crypto checks the cryptographic instructions Go uses on arm64
// when HWCAP announces them (AES, PMULL, SHA1, SHA256): it hashes and
// encrypts, runs itself again with GODEBUG=cpu.all=off (Go's generic code)
// and compares. It prints "ok" or what went wrong.
package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"fmt"
	"os"
	"os/exec"
	"strings"
	_ "unsafe" // for linkname
)

// getAuxv is what the runtime got: Go's own cryptography follows AT_HWCAP
// in it. (golang.org/x/sys/cpu asks the runtime too early, before its
// init sets the hook, and so reads /proc/self/auxv instead.)
//
//go:linkname getAuxv runtime.getAuxv
func getAuxv() []uintptr

const (
	atHWCAP     = 16
	hwcapCrypto = 1<<3 | 1<<4 | 1<<5 | 1<<6 // AES, PMULL, SHA1, SHA2
)

func results() (string, error) {
	var b strings.Builder
	data := make([]byte, 1<<16+123)
	for i := range data {
		data[i] = byte(i*7 + i>>8)
	}
	for _, n := range []int{0, 3, 55, 64, 1000, len(data)} {
		fmt.Fprintf(&b, "sha1 %d %x\n", n, sha1.Sum(data[:n]))
		fmt.Fprintf(&b, "sha256 %d %x\n", n, sha256.Sum256(data[:n]))
		fmt.Fprintf(&b, "sha512 %d %x\n", n, sha512.Sum512(data[:n]))
	}
	for _, kl := range []int{16, 24, 32} {
		block, err := aes.NewCipher(data[1000 : 1000+kl])
		if err != nil {
			return "", err
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			return "", err
		}
		nonce, ad := data[100:112], data[200:213]
		for _, n := range []int{0, 15, 16, 5000} {
			ct := gcm.Seal(nil, nonce, data[:n], ad)
			pt, err := gcm.Open(nil, nonce, ct, ad)
			if err != nil || !bytes.Equal(pt, data[:n]) {
				return "", fmt.Errorf("AES-%d-GCM of %d bytes does not round trip: %v", kl*8, n, err)
			}
			fmt.Fprintf(&b, "gcm %d %d %x\n", kl*8, n, sha256.Sum256(ct))
		}
		ctr := make([]byte, 3000)
		cipher.NewCTR(block, data[300:316]).XORKeyStream(ctr, data[:len(ctr)])
		fmt.Fprintf(&b, "ctr %d %x\n", kl*8, sha256.Sum256(ctr))
	}
	return b.String(), nil
}

// Known answers, for "abc".
var known = map[string]string{
	"sha1":   "a9993e364706816aba3e25717850c26c9cd0d89d",
	"sha256": "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
	"sha512": "ddaf35a193617abacc417349ae20413112e6fa4e89a97ea20a9eeee64b55d39a2192992a274fc1a836ba3c23a3feebbd454d4423643ce80e2a9ac94fa54ca49f",
}

func main() {
	got, err := results()
	if err != nil {
		fmt.Println(err)
		return
	}
	if os.Getenv("CRYPTO_GENERIC") != "" {
		fmt.Print(got)
		return
	}
	var hwcap uintptr
	for a := getAuxv(); len(a) >= 2; a = a[2:] {
		if a[0] == atHWCAP {
			hwcap = a[1]
		}
	}
	if hwcap&hwcapCrypto != hwcapCrypto {
		fmt.Printf("HWCAP %#x lacks the cryptographic instructions\n", hwcap)
		return
	}
	abc := []byte("abc")
	for name, sum := range map[string]string{
		"sha1":   fmt.Sprintf("%x", sha1.Sum(abc)),
		"sha256": fmt.Sprintf("%x", sha256.Sum256(abc)),
		"sha512": fmt.Sprintf("%x", sha512.Sum512(abc)),
	} {
		if sum != known[name] {
			fmt.Printf("%s(abc) = %s, want %s\n", name, sum, known[name])
			return
		}
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "CRYPTO_GENERIC=1", "GODEBUG=cpu.all=off")
	want, err := cmd.Output()
	if err != nil {
		fmt.Println("generic run:", err)
		return
	}
	if got != string(want) {
		g, w := strings.Split(got, "\n"), strings.Split(string(want), "\n")
		for i := range g {
			if i >= len(w) || g[i] != w[i] {
				fmt.Printf("got %q\nwant (generic) %q\n", g[i], w[min(i, len(w)-1)])
				return
			}
		}
		fmt.Println("output differs from the generic code's")
		return
	}
	fmt.Println("ok")
}
