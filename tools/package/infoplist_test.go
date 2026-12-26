package main

import (
	"bytes"
	"debug/macho"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// A Go program for macOS gets the Info.plist, can be signed, and runs.
func TestInfoPlist(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	os.WriteFile(src, []byte("package main\n\nfunc main() { println(\"ran\") }\n"), 0o644)
	prog := filepath.Join(dir, "prog")
	build := exec.Command("go", "build", "-o", prog, src)
	build.Env = append(os.Environ(), "GOOS=darwin", "GOARCH=arm64", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	plist, err := os.ReadFile("../../packaging/macos/bacon.plist")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(prog)
	plist = compactPlist(plist)
	if bytes.Contains(plist, []byte("<!--")) || bytes.Contains(plist, []byte("\n\t")) || !bytes.Contains(plist, []byte("<key>NSCameraUsageDescription</key>")) {
		t.Errorf("compacted: %s", plist)
	}
	out, err := addInfoPlist(b, plist)
	if err != nil {
		t.Fatal(err)
	}
	f, err := macho.NewFile(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if s := f.Section("__info_plist"); s == nil || s.Seg != "__TEXT" {
		t.Fatalf("no __TEXT,__info_plist: %v", s)
	}
	if _, err := addInfoPlist(out, plist); err == nil {
		t.Error("added a second one")
	}
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		return
	}
	os.WriteFile(prog, out, 0o755)
	if out, err := exec.Command("codesign", "-f", "-s", "-", prog).CombinedOutput(); err != nil {
		t.Fatalf("codesign: %v: %s", err, out)
	}
	if out, err := exec.Command(prog).CombinedOutput(); err != nil || string(out) != "ran\n" {
		t.Fatalf("%v: %q", err, out)
	}
	if out, _ := exec.Command("otool", "-P", prog).CombinedOutput(); !bytes.Contains(out, []byte("NSMicrophoneUsageDescription")) {
		t.Errorf("otool -P: %s", out)
	}
}
