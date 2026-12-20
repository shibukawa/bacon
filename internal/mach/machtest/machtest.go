//go:build darwin && arm64

// Package machtest finds the stub process for tests.
package machtest

import (
	"os"
	"testing"
)

// Stub returns the path of the stub (bacon-stub, from bacon-contrib) that
// BACON_STUB names, as for bacon itself. It skips the test without one:
//
//	go run ./tools/package macos -out /tmp/bacon-macos
//	BACON_STUB=/tmp/bacon-macos/bin/bacon-stub go test ./...
func Stub(t testing.TB) string {
	t.Helper()
	p := os.Getenv("BACON_STUB")
	if p == "" {
		t.Skip("no stub: set BACON_STUB (go run ./tools/package macos -out DIR gives one)")
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatal("BACON_STUB:", err)
	}
	return p
}
