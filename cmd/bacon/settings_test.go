package main

import (
	"os"
	"testing"
)

func TestSettings(t *testing.T) {
	root := t.TempDir()
	if s := loadSettings(root); s.Names {
		t.Error("on without a file")
	}
	if err := changeSettings(root, func(s *settings) { s.Names = true }); err != nil {
		t.Fatal(err)
	}
	if s := loadSettings(root); !s.Names {
		t.Error("the choice was not kept")
	}
	if err := changeSettings(root, func(s *settings) { s.Names = false }); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(settingsFile(root)); string(b) != "{}" {
		t.Errorf("file %q", b)
	}
	os.WriteFile(settingsFile(root), []byte("not JSON"), 0o600)
	if s := loadSettings(root); s.Names {
		t.Error("on with a broken file")
	}
}
